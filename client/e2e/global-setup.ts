import { execFileSync, spawn } from 'node:child_process'
import crypto from 'node:crypto'
import fs from 'node:fs'
import net from 'node:net'
import os from 'node:os'
import path from 'node:path'
import {
  backendPort,
  binDir,
  certPath,
  clientDir,
  configPath,
  extraWorkspaceDir,
  helloContent,
  keyPath,
  logDir,
  origin,
  pidsFile,
  pluginRepoDir,
  platformCLI,
  platformdBinary,
  proxyScript,
  repoRoot,
  runtimeDir,
  stateDir,
  tlsDir,
  tlsPort,
  tmpDir,
  webappBackendPort,
  webappOrigin,
  webappPort,
  workspaceDir,
  workspaceHelloFile,
  workspaceWeirdName,
} from './support/env'
import { isAlive, readPids, sleep, stopProcess, writePids } from './support/process'

function findGoEnv(): NodeJS.ProcessEnv {
  const home = os.homedir()
  const pathEntries = [
    path.join(home, '.local', 'go', 'bin'),
    path.join(home, '.local', 'bin'),
    process.env.PATH ?? '',
  ].filter((entry) => entry.length > 0)
  return {
    ...process.env,
    PATH: pathEntries.join(path.delimiter),
    GOCACHE: process.env.GOCACHE ?? path.join(repoRoot, '.cache', 'go-build'),
    GOMODCACHE: process.env.GOMODCACHE ?? path.join(repoRoot, '.cache', 'go-mod'),
    GOPATH: process.env.GOPATH ?? path.join(repoRoot, '.cache', 'go'),
    GOTOOLCHAIN: process.env.GOTOOLCHAIN ?? 'local',
    GOPROXY: process.env.GOPROXY ?? 'https://goproxy.cn,https://proxy.golang.org,direct',
  }
}

function runChecked(command: string, args: string[], options: { cwd?: string; env?: NodeJS.ProcessEnv }): void {
  execFileSync(command, args, {
    cwd: options.cwd ?? repoRoot,
    env: options.env ?? process.env,
    stdio: 'inherit',
  })
}

async function waitForPort(port: number, timeoutMs: number): Promise<void> {
  const deadline = Date.now() + timeoutMs
  while (Date.now() < deadline) {
    const open = await new Promise<boolean>((resolve) => {
      const socket = net.connect(port, '127.0.0.1')
      const done = (value: boolean): void => {
        socket.destroy()
        resolve(value)
      }
      socket.setTimeout(500)
      socket.once('connect', () => done(true))
      socket.once('timeout', () => done(false))
      socket.once('error', () => done(false))
    })
    if (open) return
    await sleep(100)
  }
  throw new Error(`port 127.0.0.1:${port} did not become reachable within ${timeoutMs}ms`)
}

async function waitForReady(): Promise<void> {
  const deadline = Date.now() + 45000
  let lastError = ''
  while (Date.now() < deadline) {
    if (fs.existsSync(platformCLI)) {
      try {
        const out = execFileSync(platformCLI, ['--runtime-dir', runtimeDir, 'status'], {
          cwd: repoRoot,
          env: process.env,
          encoding: 'utf8',
          stdio: ['ignore', 'pipe', 'pipe'],
        })
        if (out.includes('ready: true') && out.includes('pty') && out.includes('fs')) {
          return
        }
        lastError = out
      } catch (error) {
        lastError = String(error)
      }
    }
    await sleep(200)
  }
  throw new Error(`platformd did not become ready within 45s: ${lastError}`)
}

function writeConfig(pluginPublicKey: string, dshCommand: string): void {
  const quotes = (value: string): string => JSON.stringify(value)
  const content = [
    `listen.addr = "127.0.0.1"`,
    `listen.port = ${backendPort}`,
    `pwa.origin = ${quotes(origin)}`,
    `web.dir = ${quotes(path.join(clientDir, 'dist'))}`,
    `state.dir = ${quotes(stateDir)}`,
    `runtime.dir = ${quotes(runtimeDir)}`,
    `workspaceRoot = ${quotes(workspaceDir)}`,
    `log.level = "info"`,
    '',
    '[admin]',
    'remote = true',
    '',
    '[hostterm]',
    'enabled = true',
    'sources = ["tmux"]',
    '',
    '[webapps]',
    'enabled = true',
    `origin = ${quotes(webappOrigin)}`,
    `listen = ${quotes(`127.0.0.1:${webappBackendPort}`)}`,
    '',
    '[dsh]',
    'enabled = true',
    `command = ${quotes(dshCommand)}`,
    '',
    '[[pluginRepos]]',
    'repoId = "curated"',
    `indexUrl = ${quotes(`${origin}/plugin-repo/index.json`)}`,
    `publicKeys = [${quotes(pluginPublicKey)}]`,
    '',
    '[[workspaces]]',
    'workspaceId = "ws-legacy"',
    'label = "Workspace"',
    `root = ${quotes(workspaceDir)}`,
    'scopes = ["fs.read", "fs.write", "fs.delete", "pty.exec"]',
    '',
    '[[workspaces]]',
    'workspaceId = "ws-extra"',
    'label = "Extra"',
    `root = ${quotes(extraWorkspaceDir)}`,
    'scopes = ["fs.read", "fs.write", "pty.exec"]',
    '',
  ].join('\n')
  fs.writeFileSync(configPath, content, { mode: 0o600 })
}

function generateCert(): void {
  runChecked(
    'openssl',
    [
      'req',
      '-x509',
      '-newkey',
      'rsa:2048',
      '-nodes',
      '-keyout',
      keyPath,
      '-out',
      certPath,
      '-days',
      '2',
      '-subj',
      '/CN=localhost',
      '-addext',
      'subjectAltName=DNS:localhost,IP:127.0.0.1',
    ],
    { cwd: repoRoot },
  )
}

function spawnDetached(
  command: string,
  args: string[],
  logFile: string,
  env: NodeJS.ProcessEnv,
): number {
  const logFd = fs.openSync(logFile, 'a', 0o600)
  const child = spawn(command, args, {
    cwd: repoRoot,
    env,
    detached: true,
    stdio: ['ignore', logFd, logFd],
  })
  fs.closeSync(logFd)
  child.unref()
  if (child.pid === undefined) {
    throw new Error(`failed to spawn ${command}`)
  }
  return child.pid
}

function tail(file: string): string {
  try {
    const content = fs.readFileSync(file, 'utf8')
    return content.slice(-4000)
  } catch {
    return '(log unavailable)'
  }
}

function buildEchoPluginRepo(goEnv: NodeJS.ProcessEnv): string {
  // Build a tiny real external plugin and a signed static repository for E2E.
  const pkgRoot = path.join(tmpDir, 'echo-plugin-package')
  const binDir = path.join(pkgRoot, 'bin')
  const clientDir = path.join(pkgRoot, 'client')
  fs.mkdirSync(binDir, { recursive: true, mode: 0o700 })
  fs.mkdirSync(clientDir, { recursive: true, mode: 0o700 })
  fs.mkdirSync(pluginRepoDir, { recursive: true, mode: 0o700 })
  runChecked('go', ['build', '-o', path.join(binDir, 'plugin'), './examples/plugins/echo'], {
    cwd: repoRoot,
    env: goEnv,
  })
  const manifest = {
    manifestVersion: 1,
    id: 'dev.example.echo',
    name: 'Echo',
    version: '1.0.0',
    serverApi: '>=1 <2',
    capabilities: ['echo.v1'],
    runtime: { type: 'process', command: 'bin/plugin', args: [] },
    permissions: {},
    hostApi: [],
    clientExtension: {
      version: '1.0.0',
      mode: 'declarative',
      entry: 'client/extension.json',
      clientApi: '>=1 <2',
      hostApi: ['clipboard.write'],
    },
  }
  const extension = {
    schemaVersion: 1,
    title: 'Echo 扩展',
    blocks: [
      { type: 'heading', text: 'Echo 扩展' },
      { type: 'text', text: '由签名插件包提供声明的静态界面；不执行内联 HTML。' },
      { type: 'list', items: ['客户端只渲染白名单组件', '复制文本需要 clipboard.write 授权'] },
      { type: 'table', columns: ['插件', '能力'], rows: [['dev.example.echo', 'echo.v1']] },
      { type: 'status', text: 'Extension host OK', tone: 'info' },
      { type: 'button', label: '复制示例文本', action: { type: 'copyText', text: 'echo-extension-copy' } },
    ],
  }
  fs.writeFileSync(path.join(pkgRoot, 'manifest.json'), JSON.stringify(manifest, null, 2) + '\n', { mode: 0o644 })
  fs.writeFileSync(path.join(clientDir, 'extension.json'), JSON.stringify(extension, null, 2) + '\n', { mode: 0o644 })
  const pkgPath = path.join(pluginRepoDir, 'echo-1.0.0.tgz')
  runChecked('tar', ['-czf', pkgPath, '-C', pkgRoot, 'manifest.json', 'bin', 'client'], { cwd: repoRoot })
  const pkg = fs.readFileSync(pkgPath)
  const sha256 = crypto.createHash('sha256').update(pkg).digest('hex')
  const { publicKey, privateKey } = crypto.generateKeyPairSync('ed25519')
  const rawPublic = publicKey.export({ type: 'spki', format: 'der' }).subarray(12)
  const now = new Date()
  const index = {
    schema: 1,
    repoId: 'curated',
    generatedAt: new Date(now.getTime() - 60_000).toISOString(),
    expiresAt: new Date(now.getTime() + 60 * 60_000).toISOString(),
    plugins: [
      {
        id: 'dev.example.echo',
        name: 'Echo',
        summary: 'E2E example external plugin',
        versions: [
          {
            version: '1.0.0',
            serverApi: '>=1 <2',
            capabilities: ['echo.v1'],
            hostApi: [],
            permissions: {},
            package: { url: `${origin}/plugin-repo/echo-1.0.0.tgz`, sha256, size: pkg.length },
            clientExtension: manifest.clientExtension,
          },
        ],
      },
    ],
  }
  const indexRaw = Buffer.from(JSON.stringify(index, null, 2) + '\n')
  // Second external plugin: a self-contained inline web extension demo.
  const webPkgRoot = path.join(tmpDir, 'web-plugin-package')
  const webBinDir = path.join(webPkgRoot, 'bin')
  const webClientDir = path.join(webPkgRoot, 'client')
  fs.mkdirSync(webBinDir, { recursive: true, mode: 0o700 })
  fs.mkdirSync(webClientDir, { recursive: true, mode: 0o700 })
  runChecked(
    'go',
    [
      'build',
      '-ldflags',
      '-X main.pluginID=dev.example.web -X main.pluginVer=1.0.0 -X main.capability=web.v1',
      '-o',
      path.join(webBinDir, 'plugin'),
      './examples/plugins/echo',
    ],
    { cwd: repoRoot, env: goEnv },
  )
  const webManifest = {
    manifestVersion: 1,
    id: 'dev.example.web',
    name: 'Web Demo',
    version: '1.0.0',
    serverApi: '>=1 <2',
    capabilities: ['web.v1'],
    runtime: { type: 'process', command: 'bin/plugin', args: [] },
    permissions: {},
    hostApi: [],
    clientExtension: {
      version: '1.0.0',
      mode: 'web',
      entry: 'client/index.html',
      clientApi: '>=1 <2',
      hostApi: ['clipboard.write'],
    },
  }
  const webHtml = `<!doctype html>
<html><head><meta charset="utf-8"><title>Web Demo</title>
<style>body{font-family:system-ui;padding:1rem}h1{font-size:1.2rem}</style></head>
<body><h1>Web 扩展</h1><p id="status"></p><button id="copy">复制</button>
<script>
document.getElementById('status').textContent = 'WEB-EXTENSION-READY';
document.getElementById('copy').addEventListener('click', function () {
  parent.postMessage({type: 'platform.extension.copyText', text: 'web-extension-copy'}, '*');
});
</script></body></html>
`
  fs.writeFileSync(path.join(webPkgRoot, 'manifest.json'), JSON.stringify(webManifest, null, 2) + '\n', { mode: 0o644 })
  fs.writeFileSync(path.join(webClientDir, 'index.html'), webHtml, { mode: 0o644 })
  const webPkgPath = path.join(pluginRepoDir, 'web-1.0.0.tgz')
  runChecked('tar', ['-czf', webPkgPath, '-C', webPkgRoot, 'manifest.json', 'bin', 'client'], { cwd: repoRoot })
  const webPkg = fs.readFileSync(webPkgPath)
  const webSHA = crypto.createHash('sha256').update(webPkg).digest('hex')
  index.plugins.push({
    id: 'dev.example.web',
    name: 'Web Demo',
    summary: 'E2E web extension example',
    versions: [
      {
        version: '1.0.0',
        serverApi: '>=1 <2',
        capabilities: ['web.v1'],
        hostApi: [],
        permissions: {},
        package: { url: `${origin}/plugin-repo/web-1.0.0.tgz`, sha256: webSHA, size: webPkg.length },
        clientExtension: webManifest.clientExtension,
      },
    ],
  })
  // Re-marshal and re-sign now that both plugins are in the index.
  const finalIndexRaw = Buffer.from(JSON.stringify(index, null, 2) + '\n')
  fs.writeFileSync(path.join(pluginRepoDir, 'index.json'), finalIndexRaw, { mode: 0o644 })
  fs.writeFileSync(
    path.join(pluginRepoDir, 'index.json.sig'),
    crypto.sign(null, finalIndexRaw, privateKey),
    { mode: 0o644 },
  )
  return rawPublic.toString('base64')
}

export default async function globalSetup(): Promise<void> {
  const previous = readPids(pidsFile)
  if (previous.platformd !== undefined) await stopProcess(previous.platformd)
  if (previous.proxy !== undefined) await stopProcess(previous.proxy)
  if (previous.proxyWebapp !== undefined) await stopProcess(previous.proxyWebapp)

  fs.rmSync(tmpDir, { recursive: true, force: true })
  for (const dir of [binDir, stateDir, runtimeDir, workspaceDir, extraWorkspaceDir, tlsDir, logDir]) {
    fs.mkdirSync(dir, { recursive: true, mode: 0o700 })
  }
  fs.mkdirSync(path.join(workspaceDir, 'folder'), { recursive: true, mode: 0o700 })
  fs.writeFileSync(path.join(extraWorkspaceDir, 'extra-only.txt'), 'extra workspace file\n', { mode: 0o644 })
  fs.writeFileSync(workspaceHelloFile, helloContent, { mode: 0o644 })
  fs.writeFileSync(path.join(workspaceDir, 'folder', 'inside.txt'), 'inside\n', { mode: 0o644 })
  fs.writeFileSync(path.join(workspaceDir, workspaceWeirdName), 'weird name file\n', { mode: 0o644 })

  // Always test the current PWA build, then build the four real server binaries.
  runChecked('pnpm', ['build'], { cwd: clientDir, env: process.env })
  const goEnv = findGoEnv()
  for (const [name, pkg] of [
    ['platformd', './cmd/platformd'],
    ['platform', './cmd/platform'],
    ['platform-pty', './cmd/platform-pty'],
    ['platform-fs', './cmd/platform-fs'],
    ['platform-hostterm', './cmd/platform-hostterm'],
    ['platform-dsh', './cmd/platform-dsh'],
  ] as const) {
    runChecked('go', ['build', '-o', path.join(binDir, name), pkg], { cwd: repoRoot, env: goEnv })
  }

  generateCert()
  const pluginPublicKey = buildEchoPluginRepo(goEnv)
  const dshCommand = process.env.E2E_DSH_COMMAND ?? execFileSync('which', ['dsh'], { encoding: 'utf8' }).trim()
  writeConfig(pluginPublicKey, dshCommand)

  const platformLog = path.join(logDir, 'platformd.log')
  const proxyLog = path.join(logDir, 'tls-proxy.log')
  const proxyWebappLog = path.join(logDir, 'tls-proxy-webapp.log')
  // A deterministic fake tmux client lets E2E exercise hostterm.v1 without a
  // real multiplexer. It only implements the two commands hostterm uses.
  const fakeBinDir = path.join(tmpDir, 'fake-bin')
  fs.mkdirSync(fakeBinDir, { recursive: true, mode: 0o700 })
  fs.writeFileSync(
    path.join(fakeBinDir, 'tmux'),
    [
      '#!/bin/sh',
      'case "$1" in',
      '  list-sessions)',
      `    printf '$0\\tplatform-e2e\\t120\\t40\\t1766000000\\t0\\n'`,
      '    ;;',
      '  attach-session)',
      '    printf "HOST-SESSION-%s\\n" READY',
      '    while IFS= read -r line; do printf "HOST-ECHO-%s\\n" "$line"; done',
      '    ;;',
      '  *) exit 2 ;;',
      'esac',
      '',
    ].join('\n'),
    { mode: 0o755 },
  )
  const platformdEnv: NodeJS.ProcessEnv = {
    ...goEnv,
    SHELL: '/bin/sh',
    PATH: `${fakeBinDir}${path.delimiter}${goEnv.PATH ?? ''}`,
    SSL_CERT_FILE: certPath,
  }
  let platformd: number | undefined
  let proxy: number | undefined
  let proxyWebapp: number | undefined
  try {
    platformd = spawnDetached(
      platformdBinary,
      ['--config', configPath],
      platformLog,
      platformdEnv,
    )
    writePids(pidsFile, { platformd })
    proxy = spawnDetached(
      process.execPath,
      [proxyScript],
      proxyLog,
      {
        ...process.env,
        E2E_TLS_PORT: String(tlsPort),
        E2E_BACKEND_PORT: String(backendPort),
        E2E_KEY: keyPath,
        E2E_CERT: certPath,
        E2E_PLUGIN_REPO: pluginRepoDir,
      },
    )
    proxyWebapp = spawnDetached(
      process.execPath,
      [proxyScript],
      proxyWebappLog,
      {
        ...process.env,
        E2E_TLS_PORT: String(webappPort),
        E2E_BACKEND_PORT: String(webappBackendPort),
        E2E_KEY: keyPath,
        E2E_CERT: certPath,
        E2E_PLUGIN_REPO: pluginRepoDir,
      },
    )
    writePids(pidsFile, { platformd, proxy, proxyWebapp })

    await waitForReady()
    await waitForPort(tlsPort, 15000)
    await waitForPort(webappPort, 15000)
    console.log(`[e2e] real platformd ready at ${origin} (backend 127.0.0.1:${backendPort})`)
  } catch (error) {
    if (proxyWebapp !== undefined && isAlive(proxyWebapp)) await stopProcess(proxyWebapp)
    if (proxy !== undefined && isAlive(proxy)) await stopProcess(proxy)
    if (platformd !== undefined && isAlive(platformd)) await stopProcess(platformd)
    console.error(`[e2e] setup failed. platformd log:\n${tail(platformLog)}`)
    console.error(`[e2e] tls proxy log:\n${tail(proxyLog)}`)
    console.error(`[e2e] webapp tls proxy log:\n${tail(proxyWebappLog)}`)
    throw error
  }
}
