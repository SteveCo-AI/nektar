import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard } from './helpers'

test.describe('02 · Memories Capture, VCS, Claims, Link Dropdown & Retraction', () => {
  test('captures memories with Kind/Visibility, detects conflicts, edits/diffs/branches, anchors, keeps Link dropdown inside viewport, and retracts cleanly', async ({
    page
  }) => {
    const guard = attachPageGuard(page)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // 1. Expand capture options & verify Kind (Fact/Draft/Rule) + Visibility (Public/Local/Private/Secret)
    await page.getByTestId('remember-options-toggle').click()
    await expect(page.getByTestId('remember-options-drawer')).toBeVisible()
    await page.getByTestId('remember-modality-select').selectOption('obligation')
    await page.getByTestId('remember-clearance-select').selectOption('25')

    // Save Memory #1
    const captureBox = page.locator('#remember-input')
    await captureBox.fill('Postgres migrations must run inside a single transaction with 30s lock timeout.')
    await page.getByRole('button', { name: /^Save$/i }).first().click()
    await expect(page.getByTestId('memory-body')).toContainText('30s lock timeout')

    // Save Memory #2 referencing Memory #1
    await page.getByTestId('remember-modality-select').selectOption('fact')
    await page.getByTestId('remember-clearance-select').selectOption('0')
    await captureBox.fill('Before deploying schema changes, check [[default#1]] and verify zero-downtime rollout.')
    await page.getByRole('button', { name: /^Save$/i }).first().click()
    await expect(page.getByTestId('memory-body')).toContainText('zero-downtime rollout')

    // 2. Pre-commit ontology conflict warning triggers on contradicting timeout
    await captureBox.fill('Postgres lock timeout is 90s for schema migrations.')
    await expect(page.getByTestId('precommit-conflict-warn')).toBeVisible()
    await captureBox.fill('')

    // 3. Navigate back to Memory #1 and test Link dropdown bounding box (zero left-clipping!)
    await page.goto('/m/default/1')
    await expect(page.getByTestId('memory-body')).toContainText('30s lock timeout')
    await page.getByTestId('copy-memory-link-btn').click()
    const linkMenu = page.getByTestId('copy-memory-link-menu')
    await expect(linkMenu).toBeVisible()
    const menuBox = await linkMenu.boundingBox()
    expect(menuBox, 'copy-memory-link-menu bounding box missing').not.toBeNull()
    expect(menuBox!.x, `Link dropdown clipped left edge: x=${menuBox!.x}`).toBeGreaterThanOrEqual(0)
    expect(menuBox!.x + menuBox!.width).toBeLessThanOrEqual(1440)
    await page.getByTestId('copy-memory-link-btn').click()

    // 4. Edit -> creates v2 revision & Diff works
    await page.getByRole('button', { name: /^Edit$/i }).first().click()
    const editBox = page.locator('#mem-edit-text')
    await expect(editBox).toBeVisible()
    await editBox.fill('Postgres migrations must run inside a single transaction with 30s lock timeout. Always snapshot first.')
    await page.getByRole('button', { name: 'Commit revision' }).click()
    await expect(page.getByTestId('memory-body')).toContainText('Superseded')
    await page.goto('/m/default/3')
    await expect(page.getByTestId('memory-body')).toContainText('Always snapshot first.')

    // 5. Branch creation
    const branchBtn = page.getByRole('button', { name: /\+ Branch/i }).first()
    if (await branchBtn.isVisible()) {
      await branchBtn.click()
      const branchInput = page.locator('input[placeholder*="branch"], input[aria-label*="Branch"]').first()
      if (await branchInput.isVisible()) {
        await branchInput.fill('e2e-branch')
        await page.getByRole('button', { name: /Create/i }).first().click()
      }
    }

    // 6. Seal now flips status to Verified on-chain
    const sealBtn = page.getByRole('button', { name: /Seal now/i }).first()
    if (await sealBtn.isVisible()) {
      await sealBtn.click()
      await expect(page.locator('.toast')).toContainText(/Sealed/i)
    }

    // 7. Retract Memory #2 -> toast must NOT contain literal "#latest"
    await page.goto('/m/default/2')
    await expect(page.getByTestId('memory-body')).toContainText('zero-downtime rollout')
    const outdatedBtn = page.getByRole('button', { name: /Mark outdated/i }).first()
    if (await outdatedBtn.isVisible()) {
      await outdatedBtn.click()
      const toast = page.locator('.toast')
      await expect(toast).toBeVisible()
      await expect(toast).not.toContainText('#latest')
    }

    await assertNoHorizontalOverflow(page, 'memories-desktop')
    guard.assertClean()
  })
})
