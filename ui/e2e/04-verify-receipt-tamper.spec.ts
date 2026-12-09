import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard, seedGroundedReceipt, seedMemory } from './helpers'

test.describe('04 · Verify Lens, Cryptographic Tamper Rejection & Invalid Receipt Handling', () => {
  test('verifies latest receipt, FAILS closed on Tamper 1 byte, restores clean proof, and rejects invalid tokens honestly without blaming privacy lock', async ({
    page,
    request
  }) => {
    const guard = attachPageGuard(page)
    await seedMemory(request, {
      memory: 'invoice-credit-sla',
      text: 'Account #4821 is approved for a $500 billing credit under voucher policy v2.3.'
    })
    const { receiptToken } = await seedGroundedReceipt(
      request,
      'What billing credit was Account #4821 approved for under voucher policy v2.3?',
      'invoice-credit-sla'
    )

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')
    await page.getByRole('button', { name: 'Verify', exact: true }).click()

    // 1. Verify valid receipt token
    const verifyIn = page.locator('input[placeholder*="proof code"], input[placeholder*="nektarr1"]').first()
    await verifyIn.fill(receiptToken)
    await page.getByRole('button', { name: /^Verify$/i }).last().click()
    await expect(page.locator('.ok-title')).toContainText(/Verified|Saved locally/i)
    await expect(page.getByRole('button', { name: 'Download .receipt.json' })).toBeEnabled()

    // 2. Regression P0-2: "Tamper 1 byte & re-verify" MUST fail verification (verdict red)!
    await page.getByRole('button', { name: /Tamper 1 byte/i }).click()
    await expect(page.locator('.ok-bar.bad')).toBeVisible()
    await expect(page.locator('.ok-title')).toContainText(/Integrity check failed/i)
    await expect(page.locator('.ok-title')).not.toContainText(/Verified · Matches/i)
    await expect(page.getByRole('button', { name: 'Download .receipt.json' })).toBeDisabled()

    // 3. Restore original returns to valid verdict
    await page.getByRole('button', { name: /Restore original/i }).click()
    await expect(page.locator('.ok-title')).toContainText(/Verified|Saved locally/i)
    await expect(page.getByRole('button', { name: 'Download .receipt.json' })).toBeEnabled()

    // 4. Regression P0-3: Invalid receipt token must report "Invalid receipt token", NOT "Blocked · Private memory lock"
    await verifyIn.fill('nektarr1.badtoken')
    await page.getByRole('button', { name: /^Verify$/i }).last().click()
    await expect(page.locator('.ok-title')).toContainText(/Invalid receipt token/i)
    await expect(page.locator('.ok-title')).not.toContainText(/Private memory lock/i)
    await expect(page.getByTestId('four-point-trust')).not.toContainText(/above caller access/i)
    await expect(page.getByRole('button', { name: 'Download .receipt.json' })).toBeDisabled()

    // 5. Standalone /verify HTML page loads cleanly & verifies hash token
    await page.goto('/')
    await page.goto(`/verify#${encodeURIComponent(receiptToken)}`)
    await expect(page.locator('#out')).toBeVisible()
    await expect(page.locator('#out')).toContainText(/billing credit/i)

    await assertNoHorizontalOverflow(page, 'verify-desktop')
    guard.assertClean()
  })
})
