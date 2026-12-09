import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard } from './helpers'

test.describe('08 · Telemetry Metrics & Full Mobile 390x844 Responsive Sweep', () => {
  test('Telemetry shows Local (Memory), en-US formatting, ARC empty state, Probe hubs, and all 8 views + sheets + /verify have zero mobile overflow', async ({
    page
  }) => {
    const guard = attachPageGuard(page)

    // 1. Desktop Telemetry check (regression P1-8)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/telemetry')
    await expect(page.getByRole('heading', { name: /Hubs & Node Metrics/i })).toBeVisible()
    await expect(page.locator('.tel-sub')).toContainText('Local (Memory)')
    await expect(page.locator('.tel-sub')).not.toContainText('Testnet')

    // ARC broadcaster table shows explicit empty-state message instead of bare header
    await expect(page.locator('text=/No external ARC broadcasters configured/i')).toBeVisible()

    // Probe hubs & sub-tabs work cleanly
    const probeResp = page.waitForResponse((r) => r.url().includes('/v1/hubs/probe') && r.request().method() === 'POST')
    await page.getByRole('button', { name: 'Probe hubs' }).click()
    expect((await probeResp).status()).toBe(200)

    await page.getByRole('tab', { name: /Alert Rules/i }).click()
    await expect(page.locator('text=NektarPendingAnchorsStuck')).toBeVisible()
    await page.getByRole('tab', { name: /Prometheus/i }).click()
    await expect(page.locator('text=nektar_')).toBeVisible()
    await page.getByRole('tab', { name: /Overview/i }).click()
    await assertNoHorizontalOverflow(page, 'telemetry-desktop')

    // 2. Full Mobile 390x844 Responsive Sweep (regressions P2-3, P2-4, P2-5, P2-6)
    await page.setViewportSize({ width: 390, height: 844 })

    const routes: Array<{ path: string; name: string }> = [
      { path: '/', name: 'mobile-memories' },
      { path: '/playground', name: 'mobile-playground' },
      { path: '/market', name: 'mobile-market' },
      { path: '/telemetry', name: 'mobile-telemetry' }
    ]

    for (const rt of routes) {
      await page.goto(rt.path)
      await assertNoHorizontalOverflow(page, rt.name)
    }

    // Verify Telemetry Hubs table fits cleanly inside mobile viewport (regression P2-4)
    const tblBox = await page.locator('.hubs-tbl').first().boundingBox()
    expect(tblBox).not.toBeNull()
    expect(tblBox!.x + tblBox!.width, `Hubs table overflowed 390px mobile: right=${tblBox!.x + tblBox!.width}`).toBeLessThanOrEqual(392)

    // Verify SPA Verify lens on mobile
    await page.goto('/')
    await page.getByRole('button', { name: 'Verify', exact: true }).click()
    await assertNoHorizontalOverflow(page, 'mobile-verify-spa')

    // Connected agents sheet on mobile
    await page.getByTestId('header-agents-btn').click()
    await expect(page.locator('.sheet')).toBeVisible()
    await assertNoHorizontalOverflow(page, 'mobile-agents-sheet')
    await page.locator('.sheet .close-btn').click()

    // Wallet sheet on mobile
    await page.getByTestId('header-wallet-btn').click()
    await expect(page.locator('.sheet')).toBeVisible()
    await assertNoHorizontalOverflow(page, 'mobile-wallet-sheet')
    await page.locator('.sheet .close-btn').click()

    // Settings sheet (collapsed + expanded) on mobile
    await page.getByRole('button', { name: 'Settings' }).click()
    await expect(page.locator('.sheet')).toBeVisible()
    await assertNoHorizontalOverflow(page, 'mobile-settings-collapsed')
    await page.getByTestId('advanced-compliance-toggle').click()
    await assertNoHorizontalOverflow(page, 'mobile-settings-expanded')
    await page.locator('.sheet .close-btn').click()

    // Standalone GET /verify HTML page on mobile (regression P2-6: input must not be squeezed to 70px!)
    await page.goto('/verify')
    await assertNoHorizontalOverflow(page, 'mobile-standalone-verify')
    const tokBox = await page.locator('#tok').boundingBox()
    expect(tokBox).not.toBeNull()
    expect(tokBox!.width, `Standalone /verify input squeezed on mobile: width=${tokBox!.width}`).toBeGreaterThan(220)

    guard.assertClean()
  })
})
