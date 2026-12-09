import { expect, test } from '@playwright/test'

const SEED_FACT =
  'Refund policy v4.2: enterprise accounts qualify for a 45-day full refund with ticket approval.'

test.describe('Nektar 4-Tab Interactive Playground', () => {
  test('renders all 4 tabs cleanly on desktop and mobile with zero console/page errors', async ({ page }) => {
    const errors: string[] = []
    page.on('pageerror', (err) => errors.push(`pageerror: ${err.message}`))
    page.on('console', (msg) => {
      if (msg.type() === 'error') errors.push(`console.error: ${msg.text()}`)
    })

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')
    await page.getByRole('button', { name: 'Playground', exact: true }).click()
    await expect(page.getByTestId('playground-workbench')).toBeVisible()

    // Switch through all 4 flat tabs
    await expect(page.getByTestId('pg-tab-chat')).toHaveAttribute('aria-selected', 'true')
    await expect(page.getByTestId('playground-preflight')).toBeVisible()

    await page.getByTestId('pg-tab-docks').click()
    await expect(page.getByTestId('pg-tab-docks')).toHaveAttribute('aria-selected', 'true')

    await page.getByTestId('pg-tab-wire').click()
    await expect(page.getByTestId('pg-tab-wire')).toHaveAttribute('aria-selected', 'true')

    await page.getByTestId('pg-tab-tools').click()
    await expect(page.getByTestId('pg-tab-tools')).toHaveAttribute('aria-selected', 'true')

    // Mobile viewport smoke check
    await page.setViewportSize({ width: 390, height: 844 })
    await page.getByTestId('pg-tab-chat').click()
    await expect(page.getByTestId('playground-preflight')).toBeVisible()
    await page.getByTestId('pg-tab-docks').click()
    await expect(page.getByTestId('pg-tab-docks')).toHaveAttribute('aria-selected', 'true')

    expect(errors).toEqual([])
  })

  test('Test Chat: grounds answer in SEP-1865 iframe, previews CLI Markdown & Raw JSON, and refuses ungrounded prompts', async ({
    page,
    request
  }) => {
    // Seed a deterministic fact through real POST /mcp
    const seedRes = await request.post('/mcp', {
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json, text/event-stream'
      },
      data: {
        jsonrpc: '2.0',
        id: 'seed-1',
        method: 'tools/call',
        params: {
          name: 'remember',
          arguments: { memory: 'default', text: SEED_FACT }
        }
      }
    })
    expect(seedRes.ok()).toBeTruthy()

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')
    await page.getByRole('button', { name: 'Playground', exact: true }).click()
    await expect(page.getByTestId('playground-workbench')).toBeVisible()

    // Ask grounded question via Test Chat input
    const input = page.locator('#pg-chat-question')
    await input.fill('What is the enterprise refund policy v4.2?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()

    // Assert SEP-1865 iframe mounts, handshakes (data-ready=true), and auto-resizes
    const iframe = page.getByTestId('mcp-app-frame').first()
    await expect(iframe).toBeVisible()
    await expect(iframe).toHaveAttribute('data-ready', 'true')

    const box = await iframe.boundingBox()
    expect(box?.height ?? 0).toBeGreaterThan(56)

    // Verify underlined verified claim renders inside the sandboxed SEP-1865 guest DOM
    const guest = page.frameLocator('[data-testid="mcp-app-frame"]').first()
    const phrase = guest.locator('.v-phrase').first()
    await expect(phrase).toBeVisible()
    await phrase.hover()
    await expect(guest.locator('.mem-popover')).toBeVisible()

    // Toggle to CLI Markdown and assert real receipt footer renders
    const firstTurn = page.getByTestId('playground-turn').first()
    await firstTurn.getByRole('button', { name: 'CLI Markdown' }).click()
    const cliPreview = firstTurn.getByTestId('cli-markdown-preview')
    await expect(cliPreview).toBeVisible()
    await expect(cliPreview).toContainText('receipt: nektarr1.')

    // Toggle to Raw JSON and assert grounded=true
    await firstTurn.getByRole('button', { name: 'Raw JSON' }).click()
    const jsonPreview = firstTurn.getByTestId('raw-json-preview')
    await expect(jsonPreview).toBeVisible()
    await expect(jsonPreview).toContainText('"grounded": true')

    // Ask an honest ungrounded question and verify refusal without receipt token
    await input.fill('What is our Mars orbital telemetry retention cadence?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()

    const secondTurn = page.getByTestId('playground-turn').nth(1)
    await expect(secondTurn).toBeVisible()
    await secondTurn.getByRole('button', { name: 'Raw JSON' }).click()
    const ungroundedJson = secondTurn.getByTestId('raw-json-preview')
    await expect(ungroundedJson).toContainText('"grounded": false')
    await expect(ungroundedJson).not.toContainText('nektarr1.')
  })

  test('Active AI Docks & Live Wire: runs 3-layer verification and flips Cursor to Live via zero-poll SSE', async ({
    page,
    request
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // Verify AppsSheet -> "Verify in Playground ->" opens Active AI Docks directly
    await page.getByTestId('header-agents-btn').click()
    await page.getByTestId('apps-verify-in-playground').click()
    await expect(page.getByTestId('pg-tab-docks')).toHaveAttribute('aria-selected', 'true')

    // Click "Verify all docked" and wait for POST /v1/dock/verify 200 OK
    const verifyRespPromise = page.waitForResponse(
      (res) => res.url().includes('/v1/dock/verify') && res.request().method() === 'POST'
    )
    await page.getByRole('button', { name: 'Verify all docked' }).click()
    const verifyResp = await verifyRespPromise
    expect(verifyResp.status()).toBe(200)

    // Switch filter to All so Cursor row is guaranteed visible regardless of host installs
    await page.getByRole('button', { name: /^All \(/ }).click()
    const cursorRow = page.getByTestId('dock-row-cursor')
    await expect(cursorRow).toBeVisible()

    // Simulate external Cursor AI app calling POST /mcp with X-Nektar-Client: Cursor
    const extRes = await request.post('/mcp', {
      headers: {
        'Content-Type': 'application/json',
        Accept: 'application/json, text/event-stream',
        'X-Nektar-Client': 'Cursor'
      },
      data: {
        jsonrpc: '2.0',
        id: 'ext-cursor-1',
        method: 'tools/call',
        params: {
          name: 'recall',
          arguments: { query: 'refund policy', limit: 3 }
        }
      }
    })
    expect(extRes.ok()).toBeTruthy()

    // Assert Cursor row updates to Live automatically via SSE (without reload!)
    await expect(cursorRow).toContainText(/Live/i)

    // Switch to Live Wire tab and verify Cursor appears in observed clients
    await page.getByTestId('pg-tab-wire').click()
    await expect(page.getByTestId('live-wire-clients')).toContainText('Cursor')
  })

  test('Tools & Hooks: executes direct MCP JSON-RPC call and native Cursor hook dry-run', async ({ page }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')
    await page.getByRole('button', { name: 'Playground', exact: true }).click()
    await page.getByTestId('pg-tab-tools').click()

    // Direct MCP JSON-RPC Tool Tester: select "node" preset and call tool
    await page.locator('.preset-btn', { hasText: 'node' }).click()
    await page.getByRole('button', { name: 'Call tool' }).click()

    const toolOut = page.getByTestId('tool-tester-output')
    await expect(toolOut).toBeVisible()
    await expect(toolOut).toContainText('"jsonrpc": "2.0"')

    // Native Lifecycle Hook Dry-Run: default is cursor + prefetch
    await page.getByRole('button', { name: 'Run hook dry-run' }).click()

    const hookOut = page.getByTestId('hook-tester-output')
    await expect(hookOut).toBeVisible()
    await expect(hookOut).toContainText('valid JSON')
    await expect(hookOut).toContainText('"continue":true')
  })

  test('Settings: labels Gear 1 PLONK & Gear 2 Groth16 ZK as Experimental and disabled by default with live opt-in toggle', async ({
    page
  }) => {
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // Open Settings sheet and expand Advanced Compliance drawer
    await page.getByRole('button', { name: 'Settings' }).click()
    await page.getByTestId('advanced-compliance-toggle').click()
    const zkSection = page.getByTestId('zk-determinism-controls')
    await expect(zkSection).toBeVisible()
    await expect(zkSection).toContainText('Off (Standard SPV)')

    const optInBox = page.getByTestId('zk-experimental-optin')
    await expect(optInBox).toBeVisible()

    const checkbox = optInBox.locator('input[type="checkbox"]')
    await expect(checkbox).not.toBeChecked()
    await expect(page.getByTestId('zk-gear1-card')).toHaveCount(0)
    await expect(page.getByTestId('zk-gear2-card')).toHaveCount(0)

    // Opt in via live toggle -> reveals Gear 1 & Gear 2 (Experimental) cards
    const enableResp = page.waitForResponse(
      (res) => res.url().includes('/v1/zk/policy') && res.request().method() === 'POST'
    )
    await checkbox.check()
    expect((await enableResp).status()).toBe(200)

    await expect(zkSection).toContainText('Experimental · On')
    await expect(page.getByTestId('zk-gear1-card')).toBeVisible()
    await expect(page.getByTestId('zk-gear1-card')).toContainText('(Experimental)')
    await expect(page.getByTestId('zk-gear2-card')).toBeVisible()
    await expect(page.getByTestId('zk-gear2-card')).toContainText('(Experimental)')

    // Opt back out -> collapses experimental ZK cards cleanly
    const disableResp = page.waitForResponse(
      (res) => res.url().includes('/v1/zk/policy') && res.request().method() === 'POST'
    )
    await checkbox.uncheck()
    expect((await disableResp).status()).toBe(200)

    await expect(zkSection).toContainText('Off (Standard SPV)')
    await expect(page.getByTestId('zk-gear1-card')).toHaveCount(0)
    await expect(page.getByTestId('zk-gear2-card')).toHaveCount(0)
  })
})
