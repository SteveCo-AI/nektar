import { defineConfig } from '@playwright/test'

const port = process.env.NEKTAR_E2E_PORT || '19530'
const baseURL = `http://127.0.0.1:${port}`

export default defineConfig({
  testDir: './e2e',
  timeout: 45_000,
  expect: {
    timeout: 10_000
  },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [['list']],
  use: {
    baseURL,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure'
  },
  webServer: {
    command: 'node ./e2e/start-daemon.mjs',
    url: `${baseURL}/state`,
    reuseExistingServer: false,
    timeout: 30_000,
    env: {
      NEKTAR_E2E_PORT: port,
      ...(process.env.NEKTAR_BIN ? { NEKTAR_BIN: process.env.NEKTAR_BIN } : {})
    }
  }
})
