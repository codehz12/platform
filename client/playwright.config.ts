import fs from 'node:fs'
import path from 'node:path'
import { defineConfig } from '@playwright/test'
import { clientDir, origin, tmpDir } from './e2e/support/env'

function findChromiumExecutable(): string {
  const candidates = [
    process.env.PLAYWRIGHT_BROWSERS_PATH,
    path.resolve(process.cwd(), '..', '.cache', 'ms-playwright'),
    path.resolve(clientDir, '..', '.cache', 'ms-playwright'),
  ].filter((value): value is string => typeof value === 'string' && value.length > 0)

  for (const base of candidates) {
    if (!fs.existsSync(base)) continue
    for (const entry of fs.readdirSync(base)) {
      if (!entry.startsWith('chromium-')) continue
      for (const relative of [
        path.join('chrome-linux64', 'chrome'),
        path.join('chrome-linux', 'chrome'),
        path.join('chrome-mac', 'Chromium.app', 'Contents', 'MacOS', 'Chromium'),
      ]) {
        const executable = path.join(base, entry, relative)
        if (fs.existsSync(executable)) return executable
      }
    }
  }
  throw new Error(
    'Playwright Chromium not found under project .cache/ms-playwright; run ' +
      '`cd client && PLAYWRIGHT_BROWSERS_PATH="$PWD/../.cache/ms-playwright" pnpm exec playwright install chromium`',
  )
}

export default defineConfig({
  testDir: './e2e',
  testMatch: '**/*.spec.ts',
  fullyParallel: false,
  workers: 1,
  timeout: 60_000,
  expect: { timeout: 15_000 },
  retries: 0,
  reporter: [['list']],
  outputDir: path.join(tmpDir, 'test-results'),
  globalSetup: './e2e/global-setup.ts',
  globalTeardown: './e2e/global-teardown.ts',
  use: {
    baseURL: origin,
    ignoreHTTPSErrors: true,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
    viewport: { width: 412, height: 915 },
    hasTouch: true,
    isMobile: true,
    launchOptions: {
      executablePath: findChromiumExecutable(),
      args: ['--no-sandbox', '--disable-dev-shm-usage'],
    },
  },
})
