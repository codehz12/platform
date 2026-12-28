import fs from 'node:fs'
import path from 'node:path'
import { expect, test, type Page } from '@playwright/test'
import {
  adminPairingCodeFromCLI,
  helloContent,
  extraWorkspaceDir,
  origin,
  pairingCodeFromCLI,
  runPlatform,
  tmpDir,
  websocketOrigin,
  workspaceDir,
  workspaceWeirdName,
} from './support/env'

async function pair(page: Page): Promise<void> {
  const code = pairingCodeFromCLI()
  await page.goto(`${origin}/#pair=${encodeURIComponent(code)}`)
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  await expect(page).not.toHaveURL(/#pair=/)
}

test('pairs from the fragment, clears it, and restores the device session after reload', async ({ page }) => {
  const code = pairingCodeFromCLI()
  await page.goto(`${origin}/#pair=${encodeURIComponent(code)}`)

  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  await expect(page).not.toHaveURL(/#pair=/)
  await expect(page.locator('body')).not.toContainText('需要配对')
  // Operator devices have no admin capability and therefore no plugin center entry.
  await expect(page.locator('[data-action="plugins"]')).toBeHidden()
  await expect(page.locator('[data-action="empty-plugins"]')).toBeHidden()

  // The device key lives in IndexedDB; reloading must re-authenticate without pairing again.
  await page.reload()
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  await expect(page.locator('body')).not.toContainText('需要配对')
  await expect(page).not.toHaveURL(/#pair=/)
})

test('shows the start home with quick actions and hides it after opening a terminal', async ({ page }) => {
  await pair(page)
  const home = page.locator('[data-role="shell-home"]')
  await expect(home).toBeVisible()
  await expect(home.locator('[data-action="empty-new-terminal"]')).toBeVisible()
  await expect(home.locator('[data-action="empty-find-terminal"]')).toBeVisible()
  await expect(home.locator('[data-action="empty-open-files"]')).toBeVisible()
  await home.locator('[data-action="empty-new-terminal"]').click()
  await expect(home).toBeHidden()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 20_000 })
})

test('terminal accepts real keyboard input, echoes command output, and splits to a second terminal', async ({ page }) => {
  await pair(page)
  await page.locator('[data-action="new-terminal"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 15_000 })
  await expect(page.locator('.terminal-surface .xterm-helper-textarea')).toBeAttached()

  await page.locator('.terminal-surface .xterm-helper-textarea').focus()
  await page.keyboard.type("printf 'RESULT-%s\\n' 42")
  await page.keyboard.press('Enter')
  await expect(page.locator('.xterm-rows')).toContainText('RESULT-42', { timeout: 20_000 })

  await page.locator('[data-action="split-right"]').click()
  await expect(page.locator('.terminal-surface')).toHaveCount(2, { timeout: 20_000 })
  await expect(page.locator('.shell-split[data-split-direction="row"]')).toHaveCount(1)
  await expect(page.locator('.terminal-surface').nth(1)).toBeVisible()
})

test('page reload restores a saved terminal view without creating a new instance', async ({ page }) => {
  await pair(page)
  await page.locator('[data-action="new-terminal"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 15_000 })

  await page.reload()
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 20_000 })
  await expect(page.locator('.terminal-surface')).toHaveCount(1)
})

test('closing a terminal tab leaves its instance running and the instance panel reattaches it', async ({ page }) => {
  await pair(page)
  await page.locator('[data-action="new-terminal"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 15_000 })
  await page.locator('.terminal-surface .xterm-helper-textarea').focus()
  await page.keyboard.type("printf 'BEFORE-CLOSE-%s\\n' ok")
  await page.keyboard.press('Enter')
  await expect(page.locator('.xterm-rows')).toContainText('BEFORE-CLOSE-ok', { timeout: 20_000 })

  // Closing the Tab detaches the local View but must not stop the server instance.
  await page.locator('.tab-close').click()
  await expect(page.locator('.terminal-surface')).toHaveCount(0)

  await page.locator('[data-action="terminal-instances"]').click()
  const instances = page.locator('.shell-terminal-instance', {
    has: page.locator('[data-action="stop-terminal-instance"]'),
  })
  await expect(instances.last()).toBeVisible({ timeout: 20_000 })
  await expect(instances.last()).toContainText('终端 · /')
  await instances.last().locator('[data-action="open-terminal-instance"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 20_000 })

  // P1b: the new View asks for restore:"snapshot" and recovers the visible screen.
  await expect(page.locator('.xterm-rows')).toContainText('BEFORE-CLOSE-ok', { timeout: 20_000 })

  // The new View is attached to the existing instance, which still accepts input.
  await page.locator('.terminal-surface .xterm-helper-textarea').focus()
  await page.keyboard.type("printf 'AFTER-REOPEN-%s\\n' yes")
  await page.keyboard.press('Enter')
  await expect(page.locator('.xterm-rows')).toContainText('AFTER-REOPEN-yes', { timeout: 20_000 })
})

test('lists a host tmux session and attaches a View without a stop action', async ({ page }) => {
  await pair(page)
  await page.locator('[data-action="terminal-instances"]').click()
  const row = page.locator('.shell-terminal-instance', { hasText: '主机会话 · platform-e2e' })
  await expect(row).toBeVisible({ timeout: 20_000 })
  await expect(row).toContainText('tmux')
  await expect(row.locator('[data-action="stop-terminal-instance"]')).toHaveCount(0)

  await row.locator('[data-action="open-terminal-instance"]').click()
  await page.locator('[data-action="close-terminal-instances"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 20_000 })
  await expect(page.locator('.xterm-rows')).toContainText('HOST-SESSION-READY', { timeout: 20_000 })

  await page.locator('.terminal-surface .xterm-helper-textarea').focus()
  await page.keyboard.type('hostping')
  await page.keyboard.press('Enter')
  await expect(page.locator('.xterm-rows')).toContainText('HOST-ECHO-hostping', { timeout: 20_000 })
})

test('file view lists entries, downloads, uploads, and renders a script-like name as text', async ({ page }) => {
  await pair(page)
  await page.locator('[data-action="open-files"]').click()

  const list = page.locator('.files-list')
  await expect(list).toContainText('hello-e2e.txt', { timeout: 20_000 })
  await expect(list).toContainText(workspaceWeirdName)
  await expect(list.locator('img')).toHaveCount(0)

  const downloadsDir = path.join(tmpDir, 'downloads')
  fs.mkdirSync(downloadsDir, { recursive: true })

  const row = page.locator('.files-entry[data-entry="hello-e2e.txt"]')
  const [download] = await Promise.all([
    page.waitForEvent('download'),
    row.locator('button[data-action="download"]').click(),
  ])
  const downloadedPath = path.join(downloadsDir, 'hello-e2e.txt')
  await download.saveAs(downloadedPath)
  expect(fs.readFileSync(downloadedPath, 'utf8')).toBe(helloContent)

  const uploadPath = path.join(downloadsDir, 'upload-e2e.txt')
  fs.writeFileSync(uploadPath, 'upload from e2e\n')
  const [chooser] = await Promise.all([
    page.waitForEvent('filechooser'),
    page.locator('.files-toolbar button[data-action="upload"]').click(),
  ])
  await chooser.setFiles(uploadPath)
  await expect(list).toContainText('upload-e2e.txt', { timeout: 20_000 })
  expect(fs.readFileSync(path.join(workspaceDir, 'upload-e2e.txt'), 'utf8')).toBe('upload from e2e\n')
})

test('selects a workspace for new file and terminal views', async ({ page }) => {
  await pair(page)
  const select = page.locator('.shell-workspace-selector select[data-role="workspace-select"]')
  await expect(select).toBeVisible({ timeout: 20_000 })
  await expect(select.locator('option')).toHaveCount(2)
  await expect(select).toHaveValue('ws-legacy')

  await select.selectOption('ws-extra')

  await page.locator('[data-action="open-files"]').click()
  const list = page.locator('.files-list')
  await expect(list).toContainText('extra-only.txt', { timeout: 20_000 })
  await expect(list).not.toContainText('hello-e2e.txt')
  expect(extraWorkspaceDir).toContain('extra-workspace')

  await page.locator('[data-action="new-terminal"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 20_000 })
  await page.locator('.terminal-surface .xterm-helper-textarea').focus()
  await page.keyboard.type("printf 'WSCHECK-%s\n' \"$(basename \"$PWD\")\"")
  await page.keyboard.press('Enter')
  await expect(page.locator('.xterm-rows')).toContainText('WSCHECK-extra-workspace', { timeout: 20_000 })
})

test('local admin CLI reports the P1 AdminService status and workspace registry', async () => {
  const status = JSON.parse(runPlatform(['admin', 'status.get'])) as {
    ready: boolean
    revision: number
    workspaces: Array<{ workspaceId: string; hostRoot?: string; state: string }>
  }
  expect(status.ready).toBe(true)
  expect(status.revision).toBeGreaterThanOrEqual(1)
  expect(status.workspaces.map((entry) => entry.workspaceId)).toEqual(['ws-legacy', 'ws-extra'])
  expect(status.workspaces[0]?.hostRoot).toBe(workspaceDir)
  expect(status.workspaces[0]?.state).toBe('available')

  const grants = JSON.parse(
    runPlatform(['admin', 'pluginGrants.list', '--params', '{"pluginId":"fs"}']),
  ) as { grants: Array<{ pluginId: string; workspaceId: string }> }
  expect(grants.grants.map((entry) => entry.workspaceId)).toEqual(['ws-legacy', 'ws-extra'])

  const plugins = JSON.parse(runPlatform(['plugins', 'list'])) as {
    plugins: Array<{ pluginId: string; builtin?: boolean; state?: string }>
  }
  const ids = plugins.plugins.map((entry) => entry.pluginId)
  expect(ids).toEqual(expect.arrayContaining(['pty', 'fs', 'hostterm']))
  expect(plugins.plugins.find((entry) => entry.pluginId === 'pty')?.builtin).toBe(true)
  expect(plugins.plugins.find((entry) => entry.pluginId === 'pty')?.state).toBe('ready')
})

test('signed plugin repository is available via the local admin CLI', async () => {
  const available = JSON.parse(runPlatform(['plugins', 'available'])) as {
    plugins: Array<{ repoId: string; pluginId: string; versions: Array<{ version: string; compatible: boolean }> }>
  }
  const echo = available.plugins.find((entry) => entry.pluginId === 'dev.example.echo')
  expect(echo?.repoId).toBe('curated')
  expect(echo?.versions[0]?.version).toBe('1.0.0')
  expect(echo?.versions[0]?.compatible).toBe(true)
})

test('remote admin pairs as admin, installs the signed example plugin, and opens its declarative extension', async ({ page }) => {
  const code = adminPairingCodeFromCLI()
  await page.goto(`${origin}/#pair=${encodeURIComponent(code)}`)
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })

  await expect(page.locator('[data-action="admin"]')).toBeVisible({ timeout: 20_000 })
  await page.locator('[data-action="admin"]').click()
  const overlay = page.locator('[data-role="management-overlay"]')
  await expect(overlay).toBeVisible({ timeout: 20_000 })
  await overlay.locator('[data-action="management-tab"][data-tab="plugins"]').click()
  await expect(overlay.locator('.management-plugin-host .plugin-center')).toBeVisible({ timeout: 20_000 })
  await expect(overlay.locator('.plugin-center-trust-banner')).toContainText('同 UID')
  await overlay.locator('[data-action="plugin-center-tab"][data-tab="marketplace"]').click()
  const search = overlay.locator('[data-role="plugin-center-market-search"]')
  const echoCard = overlay.locator('.plugin-center-market-card[data-plugin-id="dev.example.echo"]')
  await expect(echoCard).toBeVisible({ timeout: 20_000 })
  await search.fill('Echo')
  await expect(overlay.locator('[data-role="plugin-center-market-count"]')).toContainText('显示 1 /')
  await expect(echoCard).toBeVisible()
  await expect(overlay.locator('.plugin-center-market-card[data-plugin-id="dev.example.web"]')).toHaveCount(0)
  await search.fill('')
  await expect(overlay.locator('[data-role="plugin-center-market-count"]')).toContainText('显示 2 /')

  const install = overlay.locator(
    '[data-action="plugin-center-install"][data-plugin-id="dev.example.echo"]',
  )
  await expect(install).toBeVisible({ timeout: 20_000 })
  await expect(install).toBeEnabled()
  await install.click()
  await expect(overlay.locator('[data-role="plugin-center-operation"]')).toHaveAttribute(
    'data-state',
    'succeeded',
    { timeout: 30_000 },
  )
  await expect(overlay.locator('[data-role="plugin-center-reconnect-hint"]')).toBeVisible({ timeout: 20_000 })
  await overlay.locator('[data-action="plugin-center-tab"][data-tab="installed"]').click()
  const dshManaged = overlay.locator('.plugin-center-plugin-row[data-plugin-id="dsh"]')
  await expect(dshManaged).toBeVisible({ timeout: 30_000 })
  await expect(dshManaged).toContainText('内置 · 受管')
  await expect(dshManaged).toContainText('managed=true')
  await expect(dshManaged.locator('[data-action="plugin-center-update"]')).toHaveCount(0)
  await expect(dshManaged.locator('[data-action="plugin-center-remove"]')).toHaveCount(0)
  await expect(dshManaged.locator('[data-action="plugin-center-rollback"]')).toHaveCount(0)
  const installed = overlay.locator('.plugin-center-plugin-row[data-plugin-id="dev.example.echo"]')
  await expect(installed).toBeVisible({ timeout: 20_000 })
  await expect(installed).toContainText('enabled=true')
  await expect(installed).toContainText('state=ready')
  await overlay.locator('[data-action="plugin-center-tab"][data-tab="marketplace"]').click()
  const installWeb = overlay.locator(
    '[data-action="plugin-center-install"][data-plugin-id="dev.example.web"]',
  )
  await expect(installWeb).toBeVisible({ timeout: 20_000 })
  await installWeb.click()
  const installedWeb = overlay.locator('.plugin-center-plugin-row[data-plugin-id="dev.example.web"]')
  await expect(installedWeb).toHaveCount(1, { timeout: 30_000 })
  await overlay.locator('[data-action="plugin-center-tab"][data-tab="installed"]').click()
  await expect(installedWeb).toBeVisible({ timeout: 20_000 })
  await expect(installedWeb).toContainText('enabled=true')
  await overlay.locator('[data-action="management-close"]').click()
  await expect(overlay).toHaveCount(0)

  // Reloading refreshes the extension discovery list on an existing session.
  await page.reload()
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  await expect(page.locator('[data-action="admin"]')).toBeVisible({ timeout: 20_000 })
  const extensionsButton = page.locator('[data-action="extensions"]')
  await expect(extensionsButton).toBeVisible({ timeout: 20_000 })
  await extensionsButton.click()
  const extensionRow = page.locator('.shell-extension-row[data-extension-id="dev.example.echo"]')
  await expect(extensionRow).toBeVisible({ timeout: 20_000 })
  await expect(extensionRow).toContainText('Echo')
  await extensionRow.locator('[data-action="open-extension"]').click()

  const extensionView = page.locator('.extension-renderer', { hasText: 'Echo 扩展' })
  await expect(extensionView).toBeVisible({ timeout: 20_000 })
  await expect(extensionView).toContainText('Extension host OK')
  // Declarative content is text/DOM, never raw HTML insertion.
  expect(await extensionView.locator('script').count()).toBe(0)

  // Open the web-mode extension: it runs in a sandboxed opaque origin and its
  // inline script only executes under the extension resource CSP.
  await extensionsButton.click()
  const webRow = page.locator('.shell-extension-row[data-extension-id="dev.example.web"]')
  await expect(webRow).toBeVisible({ timeout: 20_000 })
  await webRow.locator('[data-action="open-extension"]').click()
  const iframe = page.locator('.extension-surface iframe')
  await expect(iframe).toBeVisible({ timeout: 20_000 })
  await expect(iframe).toHaveAttribute('sandbox', 'allow-scripts')
  const sandbox = await iframe.getAttribute('sandbox')
  expect(sandbox ?? '').not.toContain('allow-same-origin')
  const frame = page.frameLocator('.extension-surface iframe')
  await expect(frame.locator('#status')).toHaveText('WEB-EXTENSION-READY', { timeout: 20_000 })

  // The general manager still opens for workspaces/grants/devices but no longer
  // carries plugin management or plugin/jobs selectors.
  await page.locator('[data-action="admin"]').click()
  const adminOverlay = page.locator('[data-role="management-overlay"]')
  await expect(adminOverlay).toBeVisible({ timeout: 20_000 })
  await adminOverlay.locator('[data-action="management-tab"][data-tab="workspaces"]').click()
  await expect(adminOverlay.locator('.admin-workspaces')).toBeVisible({ timeout: 20_000 })
  await adminOverlay.locator('[data-action="management-tab"][data-tab="access"]').click()
  await expect(adminOverlay.locator('.admin-grants')).toBeVisible()
  await expect(adminOverlay.locator('.admin-devices')).toBeVisible()
  await expect(adminOverlay.locator('.admin-plugins')).toHaveCount(0)
  await expect(adminOverlay.locator('.admin-plugin-row')).toHaveCount(0)
  await expect(adminOverlay.locator('[data-action="admin-plugin-install"]')).toHaveCount(0)
  await adminOverlay.locator('[data-action="management-close"]').click()
  await expect(adminOverlay).toHaveCount(0)
})

test('operator opens DSH Web through the controlled app origin', async ({ page }) => {
  // DSH is now a managed plugin whose app registers asynchronously after
  // platformd starts. Wait for the platform status to advertise webapp.v1
  // before pairing, otherwise the welcome snapshot (by design) has no app.
  await expect.poll(() => runPlatform(['status']), { timeout: 30_000 }).toContain('webapp.v1')
  await pair(page)
  await expect(page.locator('[data-action="webapps"]')).toBeVisible({ timeout: 20_000 })
  await page.locator('[data-action="webapps"]').click()
  const chooser = page.locator('.shell-webapp-panel')
  await expect(chooser).toBeVisible({ timeout: 20_000 })
  const row = chooser.locator('.shell-webapp-row[data-app-id="dsh"]')
  await expect(row).toBeVisible({ timeout: 20_000 })
  await expect(row).toContainText('可用')
  await row.locator('[data-action="open-webapp"]').click()

  const iframe = page.locator('.webapp-surface iframe')
  await expect(iframe).toBeVisible({ timeout: 20_000 })
  await expect(iframe).toHaveAttribute(
    'sandbox',
    'allow-scripts allow-same-origin allow-forms allow-downloads',
  )
  const frame = page.frameLocator('.webapp-surface iframe')
  // The bootstrap page itself says "DSH Web"; wait for the real DSH onboarding/UI
  // so this test cannot pass on a still-pending bootstrap or blank frame.
  await expect(frame.locator('body')).toContainText('DeepSeek Harness', { timeout: 30_000 })
  await expect(page.locator('.webapp-error')).toBeHidden()
})

test('admin plugin center disables and re-enables the managed DSH plugin', async ({ page }) => {
  const code = adminPairingCodeFromCLI()
  await page.goto(`${origin}/#pair=${encodeURIComponent(code)}`)
  await expect(page.locator('[data-action="new-terminal"]')).toBeVisible({ timeout: 30_000 })
  page.on('dialog', (dialog) => void dialog.accept())
  await page.locator('[data-action="admin"]').click()
  const overlay = page.locator('[data-role="management-overlay"]')
  await expect(overlay).toBeVisible({ timeout: 20_000 })
  await overlay.locator('[data-action="management-tab"][data-tab="plugins"]').click()
  const row = overlay.locator('.plugin-center-plugin-row[data-plugin-id="dsh"]')
  await expect(row).toBeVisible({ timeout: 30_000 })
  await expect(row).toContainText('内置 · 受管')

  await row.locator('[data-action="plugin-center-disable"]').click()
  await expect(overlay.locator('[data-role="plugin-center-operation"]')).toHaveAttribute('data-state', 'succeeded', { timeout: 30_000 })
  await expect(row).toContainText('enabled=false', { timeout: 20_000 })
  await expect(row.locator('[data-action="plugin-center-enable"]')).toBeVisible({ timeout: 20_000 })

  await row.locator('[data-action="plugin-center-enable"]').click()
  await expect(overlay.locator('[data-role="plugin-center-operation"]')).toHaveAttribute('data-state', 'succeeded', { timeout: 30_000 })
  await expect(row).toContainText('enabled=true', { timeout: 30_000 })
  await expect(row).toContainText('state=ready', { timeout: 30_000 })
  await expect.poll(() => runPlatform(['status']), { timeout: 30_000 }).toContain('webapp.v1')
})

test('serves strict CSP and the real PWA uses only same-origin resources', async ({ page }) => {
  const requests: string[] = []
  const websocketUrls: string[] = []
  const cspErrors: string[] = []
  page.on('request', (request) => {
    requests.push(request.url())
  })
  page.on('websocket', (socket) => {
    websocketUrls.push(socket.url())
  })
  page.on('console', (message) => {
    if (message.type() === 'error' && /Content Security Policy|Refused to/i.test(message.text())) {
      cspErrors.push(message.text())
    }
  })

  await pair(page)
  await page.locator('[data-action="new-terminal"]').click()
  await expect(page.locator('.terminal-surface')).toBeVisible({ timeout: 15_000 })

  const response = await page.request.get(`${origin}/`)
  expect(response.status()).toBe(200)
  const csp = response.headers()['content-security-policy'] ?? ''
  expect(csp).toContain("default-src 'self'")
  expect(csp).toContain("script-src 'self'")
  expect(csp).toContain("object-src 'none'")
  expect(csp).toContain("frame-ancestors 'none'")
  expect(await page.locator('script:not([src])').count()).toBe(0)

  const externalRequests = requests.filter((url) => {
    try {
      const parsed = new URL(url)
      return (parsed.protocol === 'http:' || parsed.protocol === 'https:') && parsed.origin !== origin
    } catch {
      return false
    }
  })
  expect(externalRequests).toEqual([])
  expect(websocketUrls.length).toBeGreaterThan(0)
  for (const url of websocketUrls) {
    expect(url.startsWith(`${websocketOrigin}/ws`)).toBe(true)
  }
  expect(cspErrors).toEqual([])
})
