import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard, seedMemory } from './helpers'

test.describe('05 · Market Browse, My Packs, Hub Validation & Requests', () => {
  test('validates + Add hub URLs, guards + Ask network with 0 hubs, preserves Public visibility on Share, publishes/edits/unlists packs, and enforces aria-pressed', async ({
    page,
    request
  }) => {
    const guard = attachPageGuard(page)
    await seedMemory(request, {
      memory: 'deploy-checklist',
      text: 'Always run database migrations with lock_timeout=30s and verify rollback scripts before release.',
      level: 0
    })

    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/market')

    // 1. Browse tab pills have aria-pressed, zero-hub Market Launchpad on All, and filtered empty-state on Packs/Tools
    const allPill = page.getByRole('button', { name: 'All', exact: true })
    const packsPill = page.getByRole('button', { name: 'Packs', exact: true })
    const toolsPill = page.getByRole('button', { name: 'Tools', exact: true })
    await expect(allPill).toHaveAttribute('aria-pressed', 'true')
    await expect(packsPill).toHaveAttribute('aria-pressed', 'false')
    await expect(page.getByTestId('market-launchpad')).toBeVisible()
    await packsPill.click()
    await expect(packsPill).toHaveAttribute('aria-pressed', 'true')
    await expect(page.locator('.empty-box').first()).toContainText('No memory packs or WASM tools match your current filter.')
    await toolsPill.click()
    await expect(toolsPill).toHaveAttribute('aria-pressed', 'true')
    await expect(page.locator('.empty-box').first()).toContainText('No memory packs or WASM tools match your current filter.')
    await allPill.click()
    await expect(page.getByTestId('market-launchpad')).toBeVisible()

    // 2. Regression P0-6: + Add hub rejects invalid URL with visible inline error (not a silent no-op)
    await page.getByRole('button', { name: /\+ Add hub/i }).click()
    const hubForm = page.getByTestId('add-hub-form')
    await expect(hubForm).toBeVisible()
    await hubForm.locator('input').fill('not-a-url')
    await hubForm.getByRole('button', { name: /Join hub/i }).click()
    await expect(page.getByTestId('add-hub-error')).toContainText(/http:\/\/ or https:\/\//i)
    await hubForm.getByRole('button', { name: 'Cancel' }).click()

    // 3. Regression P1-5c: + Ask network shows clear zero-hub prompt when no hubs are connected
    await page.getByRole('button', { name: /\+ Ask network/i }).click()
    const askForm = page.getByTestId('ask-network-form')
    await expect(askForm).toBeVisible()
    await expect(page.getByTestId('ask-network-no-hub')).toContainText(/Connect a discovery hub first/i)
    await askForm.getByRole('button', { name: 'Cancel' }).click()

    // 4. Limits link opens Settings drawer
    await page.locator('main').getByRole('button', { name: /Limits/i }).first().click()
    await expect(page.locator('.sheet')).toContainText('Agent guardrails')
    await page.locator('.sheet .close-btn').click()

    // 5. My Packs: Share -> preserves Public (0) visibility -> Auto-generate teaser -> Publish -> Edit (Updated toast) -> Unlist
    await page.getByRole('tab', { name: /My Packs/i }).click()
    const row = page.locator('.plain-row', { hasText: /deploy checklist/i }).first()
    await expect(row).toBeVisible()
    await row.getByRole('button', { name: /Share/i }).click()

    const editor = page.getByTestId('shelf-editor-deploy-checklist')
    await expect(editor).toBeVisible()
    await expect(editor.getByLabel('Visibility')).toHaveValue('0')
    await editor.locator('button', { hasText: /Auto-generate safe teaser/i }).click()
    await editor.getByLabel('Unlock price (sats)').fill('250')
    await editor.getByRole('button', { name: /Save & publish/i }).click()
    await expect(page.locator('.toast')).toContainText(/Published/i)

    // Edit listing -> must say "Updated" (not "Published")
    const listedRow = page.locator('.plain-row', { hasText: /deploy checklist/i }).first()
    await listedRow.getByRole('button', { name: /Edit listing/i }).click()
    await page.getByTestId('shelf-editor-deploy-checklist').getByRole('button', { name: /Save & publish|Save changes/i }).click()
    await expect(page.locator('.toast')).toContainText(/Updated/i)

    // Unlist cleanly
    await listedRow.getByRole('button', { name: /Unlist/i }).click()
    await expect(page.locator('.toast')).toContainText(/Removed/i)

    // 6. Requests & History tabs render cleanly
    await page.getByRole('tab', { name: /Requests/i }).click()
    await expect(page.locator('text=/standing orders/i')).toBeVisible()
    await page.getByRole('tab', { name: /History/i }).click()
    await expect(page.locator('text=/Earned/i')).toBeVisible()

    await assertNoHorizontalOverflow(page, 'market-desktop')
    guard.assertClean()
  })
})
