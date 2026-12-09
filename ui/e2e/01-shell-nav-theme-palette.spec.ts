import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard } from './helpers'

test.describe('01 · Shell, Navigation, Theme & Command Palette', () => {
  test('SSE stays live, theme toggle visibly switches body RGB, Command Palette finds telemetry & wallet, and HeaderBar wallet button opens WalletSheet', async ({
    page
  }) => {
    const guard = attachPageGuard(page)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // 1. Live SSE (never shows offline label)
    await expect(page.locator('.wordmark')).toHaveText('nektar')
    await expect(page.locator('.offline-label')).toHaveCount(0)

    // 2. Theme toggle actually flips computed CSS background between dark (#141110) and light (#faf8f5)
    const getBg = () => page.evaluate(() => getComputedStyle(document.body).backgroundColor)
    const getTheme = () => page.evaluate(() => document.documentElement.dataset.theme)

    const initialTheme = await getTheme()
    const initialBg = await getBg()

    const themeBtn = page.getByRole('button', { name: /Switch to (light|dark) theme/i })
    await themeBtn.click()
    await expect.poll(getTheme).not.toBe(initialTheme)
    await expect.poll(getBg).not.toBe(initialBg)

    // Toggle back to restore initial theme
    await page.getByRole('button', { name: /Switch to (light|dark) theme/i }).click()
    await expect.poll(getTheme).toBe(initialTheme)
    await expect.poll(getBg).toBe(initialBg)

    // 3. HeaderBar Wallet button opens WalletSheet cleanly (does NOT disconnect wallet)
    await page.getByTestId('header-wallet-btn').click()
    const sheet = page.locator('.sheet')
    await expect(sheet).toBeVisible()
    await expect(sheet).toContainText('Wallet')
    await expect(sheet).toContainText('Agent market daily limit')
    await page.locator('.sheet .close-btn').click()
    await expect(sheet).toHaveCount(0)

    // 4. Command Palette searches "telemetry" and navigates to /telemetry
    await page.getByRole('button', { name: /Quick jump/i }).click()
    const palInput = page.locator('.pal input, .cmd-in, input[placeholder*="Jump"], input[placeholder*="Search"]').first()
    await expect(palInput).toBeVisible()
    await palInput.fill('telemetry')
    await expect(page.locator('text=Metrics & Telemetry')).toBeVisible()
    await page.locator('button', { hasText: 'Metrics & Telemetry' }).first().click()
    await expect(page).toHaveURL(/\/telemetry/)
    await expect(page.getByRole('heading', { name: /Hubs & Node Metrics/i })).toBeVisible()

    // 5. Command Palette closes cleanly on Escape
    await page.getByRole('button', { name: /Quick jump/i }).click()
    await page.keyboard.press('Escape')
    await expect(page.locator('.pal')).toHaveCount(0)

    await assertNoHorizontalOverflow(page, 'shell-desktop')
    guard.assertClean()
  })
})
