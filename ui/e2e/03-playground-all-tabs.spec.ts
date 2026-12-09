import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard, callMcpTool, seedMemory } from './helpers'

test.describe('03 · Playground All 4 Tabs (Test Chat, Active Docks, Live Wire, Tools & Hooks)', () => {
  test('Test Chat grounds via MCP with zero schema error, Active Docks has single verify button, Live Wire supports Copy & Clear, Tools & Hooks run cleanly', async ({
    page,
    request
  }) => {
    const guard = attachPageGuard(page)
    await seedMemory(request, {
      memory: 'pg-runbook',
      text: 'Production Postgres migrations require a 30s lock_timeout and zero-downtime expand-contract steps.'
    })

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/playground')
    await expect(page.getByTestId('playground-workbench')).toBeVisible()

    // 1. Tab 1: Test Chat (Local MCP groundedAnswer — regression check for P0-1 schema error!)
    const qInput = page.locator('#pg-chat-question')
    await qInput.fill('What is the production Postgres migration lock_timeout?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()

    const iframe = page.getByTestId('mcp-app-frame').first()
    await expect(iframe).toBeVisible()
    await expect(iframe).toHaveAttribute('data-ready', 'true')
    const guest = page.frameLocator('[data-testid="mcp-app-frame"]').first()
    await expect(guest.locator('.v-phrase').first()).toBeVisible()

    const firstTurn = page.getByTestId('playground-turn').first()
    await firstTurn.getByRole('button', { name: 'CLI Markdown' }).click()
    await expect(firstTurn.getByTestId('cli-markdown-preview')).toContainText('receipt: nektarr1.')
    await firstTurn.getByRole('button', { name: 'Raw JSON' }).click()
    await expect(firstTurn.getByTestId('raw-json-preview')).toContainText('"grounded": true')

    // Honest refusal on ungrounded prompt
    await qInput.fill('What is the Saturn ring toll schedule?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()
    const secondTurn = page.getByTestId('playground-turn').nth(1)
    await secondTurn.getByRole('button', { name: 'Raw JSON' }).click()
    await expect(secondTurn.getByTestId('raw-json-preview')).toContainText('"grounded": false')
    await expect(secondTurn.getByTestId('raw-json-preview')).not.toContainText('nektarr1.')

    // 2. Tab 2: Active AI Docks — single verify button (no duplicate "Verify all docks")
    await page.getByTestId('pg-tab-docks').click()
    await expect(page.getByRole('button', { name: 'Verify all docks', exact: true })).toHaveCount(0)
    await expect(page.getByRole('button', { name: 'Verify all docked', exact: true })).toBeVisible()
    await page.getByRole('button', { name: 'Verify all docked', exact: true }).click()

    // Trigger real MCP recall from Cursor to confirm live SSE update
    await callMcpTool(request, 'recall', { query: 'Postgres lock_timeout', limit: 3 }, 'Cursor')
    await page.getByRole('button', { name: /^All \(/ }).click()
    await expect(page.getByTestId('dock-row-cursor')).toContainText(/Live/i)

    // 3. Tab 3: Live Wire — events render, Copy JSON & Clear work
    await page.getByTestId('pg-tab-wire').click()
    await expect(page.getByTestId('live-wire-clients')).toContainText('Cursor')
    await expect(page.getByTestId('wire-copy-btn')).toBeVisible()
    await page.getByTestId('wire-copy-btn').click()
    await expect(page.getByTestId('wire-copy-btn')).toContainText('Copied')
    await page.getByTestId('wire-clear-btn').click()
    await expect(page.getByRole('button', { name: 'Show all' })).toBeVisible()

    // 4. Tab 4: Tools & Hooks
    await page.getByTestId('pg-tab-tools').click()
    await page.locator('.preset-btn', { hasText: 'node' }).click()
    await page.getByRole('button', { name: 'Call tool' }).click()
    await expect(page.getByTestId('tool-tester-output')).toContainText('"jsonrpc": "2.0"')
    await page.getByRole('button', { name: 'Run hook dry-run' }).click()
    await expect(page.getByTestId('hook-tester-output')).toContainText('"continue":true')

    await assertNoHorizontalOverflow(page, 'playground-desktop')
    guard.assertClean()
  })
})
