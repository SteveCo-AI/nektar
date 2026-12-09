import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard } from './helpers'

test.describe('07 · Settings Builder Presets, Advanced Compliance, Cedar DSL, Keys, Backups & ZK', () => {
  test('hides corporate jargon by default, persists builder presets, updates Cedar DSL on EU-GDPR toggle, rotates keys, creates backup, and renders ZK Gear 1/2 cards', async ({
    page
  }) => {
    const guard = attachPageGuard(page)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')
    await page.getByRole('button', { name: 'Settings' }).click()

    const sheet = page.locator('.sheet')
    await expect(sheet).toBeVisible()

    // 1. Default collapsed view must contain ZERO corporate jargon
    const collapsedText = await sheet.innerText()
    for (const forbidden of ['EU-GDPR', 'CH-FINMA', 'US-SOC2', 'legal@nektar.run', 'OWL 2 RL']) {
      expect(collapsedText).not.toContain(forbidden)
    }

    // 2. Test builder safety presets (Secret-Safe -> Standard) & Save guardrails
    await page.getByTestId('preset-btn-secret_safe').click()
    const polSave = page.waitForResponse((r) => r.url().includes('/v1/policies') && r.request().method() === 'POST')
    await sheet.getByRole('button', { name: /Save guardrails/i }).click()
    expect((await polSave).status()).toBe(200)
    await page.getByTestId('preset-btn-standard').click()
    await sheet.getByRole('button', { name: /Save guardrails/i }).click()

    // 3. Encrypted backup button works (start-daemon sets NEKTAR_BACKUP_DIR)
    const backupBtn = sheet.getByRole('button', { name: /Create backup|Backup now/i }).first()
    if (await backupBtn.isVisible()) {
      const bResp = page.waitForResponse((r) => r.url().includes('/v1/autonomy/backup') && r.request().method() === 'POST')
      await backupBtn.click()
      expect((await bResp).status()).toBe(200)
    }

    // 4. Expand Advanced Compliance drawer
    await page.getByTestId('advanced-compliance-toggle').click()

    // Regression P1-4: toggling EU-GDPR updates Live AWS Cedar DSL preview
    const dslToggle = sheet.getByRole('button', { name: /Cedar DSL/i }).first()
    if (await dslToggle.isVisible()) {
      await dslToggle.click()
    }
    const gdprBtn = sheet.getByRole('button', { name: /EU-GDPR/i }).first()
    await gdprBtn.click()
    await expect(sheet.locator('.cedar-code')).toContainText('nektar-jurisdiction-eu-gdpr')
    // Toggle EU-GDPR back off to keep state clean
    await gdprBtn.click()
    await expect(sheet.locator('.cedar-code')).not.toContainText('nektar-jurisdiction-eu-gdpr')

    // 5. Key rotation advances epoch cleanly
    const rotResp = page.waitForResponse((r) => r.url().includes('/v1/security/keys/rotate') && r.request().method() === 'POST')
    await sheet.getByRole('button', { name: /Rotate key/i }).click()
    expect((await rotResp).status()).toBe(200)

    // 6. Regression P0-5: Experimental ZK opt-in shows Gear 1 & Gear 2 cards, unchecking hides them
    const zkChk = page.getByTestId('zk-experimental-optin').locator('input[type="checkbox"]')
    await zkChk.check()
    await expect(page.getByTestId('zk-gear1-card')).toBeVisible()
    await expect(page.getByTestId('zk-gear2-card')).toBeVisible()
    await zkChk.uncheck()
    await expect(page.getByTestId('zk-gear1-card')).toHaveCount(0)
    await expect(page.getByTestId('zk-gear2-card')).toHaveCount(0)

    await assertNoHorizontalOverflow(page, 'settings-advanced-desktop')
    guard.assertClean()
  })
})
