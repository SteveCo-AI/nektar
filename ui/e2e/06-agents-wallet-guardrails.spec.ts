import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard, callMcpTool, seedMemory } from './helpers'

test.describe('06 · Connected Agents Strip, AppsSheet, WalletSheet & Live Agent Activity', () => {
  test('AgentStatusStrip navigates cleanly, AppsSheet probes MCP, WalletSheet updates limits & kill switch, and MCP recall populates Recent agent activity', async ({
    page,
    request
  }) => {
    const guard = attachPageGuard(page)
    await seedMemory(request, {
      memory: 'agent-ops',
      text: 'Use go test -count=1 ./internal/server/... before releasing backend changes.'
    })

    // Trigger real MCP recall so Recent agent activity receives a live event (regression P1-3)
    await callMcpTool(request, 'recall', { query: 'go test internal/server', limit: 3 }, 'Claude Code')

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // 1. AgentStatusStrip renders on Memories & Manage opens Connected agents sheet
    const strip = page.locator('.agent-strip')
    await expect(strip).toBeVisible()
    await strip.getByRole('button', { name: 'Manage' }).click()
    await expect(page.locator('.sheet')).toContainText('Connected agents')

    // Test MCP probe in Connected agents sheet
    const probeResp = page.waitForResponse((r) => r.url().includes('/v1/dock/probe') && r.request().method() === 'POST')
    await page.getByRole('button', { name: /Test MCP/i }).click()
    expect((await probeResp).status()).toBe(200)
    await expect(page.locator('.sheet')).toContainText(/MCP verified|Healthy/i)

    // Expand manual setup & copy snippet
    await page.locator('.sheet').getByRole('button', { name: /Manual MCP/i }).click()
    await expect(page.locator('.code-stack')).toBeVisible()
    await page.locator('.sheet .close-btn').click()

    // 2. WalletSheet via HeaderBar wallet button (regression P1-1 & P1-6)
    await page.getByTestId('header-wallet-btn').click()
    const walletSheet = page.locator('.sheet')
    await expect(walletSheet).toBeVisible()
    await expect(walletSheet).toContainText('Agent market daily limit')

    // Technical details shows distinct "Node broadcast cap" label
    await walletSheet.getByRole('button', { name: /Technical details/i }).click()
    await expect(walletSheet).toContainText('Node broadcast cap')

    // Update safety limits & save
    const maxDealIn = walletSheet.locator('label', { hasText: 'Max / deal' }).locator('input')
    const maxDayIn = walletSheet.locator('label', { hasText: 'Max / day' }).locator('input')
    await maxDealIn.fill('450')
    await maxDayIn.fill('4500')
    const polResp = page.waitForResponse((r) => r.url().includes('/v1/policies') && r.request().method() === 'POST')
    await walletSheet.getByRole('button', { name: 'Save limits' }).click()
    expect((await polResp).status()).toBe(200)
    await expect(walletSheet).toContainText('4,500 sats')

    // Kill switch shows global paused strip -> Resume clears it
    await walletSheet.getByRole('button', { name: /Pause all trading/i }).click()
    await expect(page.locator('.strip.bad')).toContainText('Autonomous trading is paused.')
    await page.locator('.sheet .close-btn').click()
    await page.locator('.strip.bad').getByRole('button', { name: 'Resume' }).click()
    await expect(page.locator('.strip.bad')).toHaveCount(0)

    // 3. Settings -> Recent agent activity shows >= 1 recorded MCP read (regression P1-3!)
    await page.getByRole('button', { name: 'Settings' }).click()
    const auditSec = page.getByTestId('access-audit-section')
    await expect(auditSec).toBeVisible()
    await expect(page.getByTestId('access-audit-row').first()).toBeVisible()
    expect(await page.getByTestId('access-audit-row').count()).toBeGreaterThanOrEqual(1)

    await assertNoHorizontalOverflow(page, 'agents-wallet-desktop')
    guard.assertClean()
  })
})
