import { expect, test } from '@playwright/test'
import { assertNoHorizontalOverflow, attachPageGuard, seedMemory } from './helpers'

test.describe('09 · Product Storyline, Quickstart, Notebooks & Prose-First Inspector', () => {
  test('enforces Memories | Playground | Verify | Market nav order, live Quickstart card, inline notebook picker + pill bar, prose-first MemoryTree, Playground->Verify tamper banner, and Market Launchpad', async ({
    page,
    request
  }) => {
    const guard = attachPageGuard(page)
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto('/')

    // 1. Top nav matches story order: Memories | Playground | Verify | Market, landing on Memories (#1)
    const navButtons = page.locator('header nav button.nav-tab')
    await expect(navButtons).toHaveCount(4)
    await expect(navButtons.nth(0)).toHaveText('Memories')
    await expect(navButtons.nth(0)).toHaveAttribute('aria-current', 'page')
    await expect(navButtons.nth(1)).toHaveText('Playground')
    await expect(navButtons.nth(2)).toHaveText('Verify')
    await expect(navButtons.nth(3)).toHaveText('Market')

    // 2. Quickstart Storyline Card appears on fresh/uncompleted node and Prefill sample rule works
    const qsCard = page.getByTestId('quickstart-story-card')
    if (await qsCard.isVisible()) {
      await expect(page.getByTestId('quickstart-beat-1')).toBeVisible()
      await expect(page.getByTestId('quickstart-beat-2')).toBeVisible()
      await expect(page.getByTestId('quickstart-beat-3')).toBeVisible()

      const prefillBtn = page.getByRole('button', { name: /Prefill sample rule/i })
      if (await prefillBtn.isVisible()) {
        await prefillBtn.click()
        await expect(page.locator('#remember-input')).toHaveValue(/migrations/i)
      }

      // Dismiss persists across full page reload
      await page.getByTestId('quickstart-dismiss-btn').click()
      await expect(qsCard).toHaveCount(0)
      await page.reload()
      await expect(page.getByTestId('quickstart-story-card')).toHaveCount(0)
    }

    // 3. Inline target notebook picker creates a brand-new named notebook directly from Capture Omnibar
    const nbSelect = page.getByTestId('capture-notebook-select')
    await expect(nbSelect).toBeVisible()
    await nbSelect.selectOption('__new__')
    const newNbIn = page.getByTestId('capture-new-notebook-input')
    await expect(newNbIn).toBeVisible()
    await newNbIn.fill('e2e-story-nb')

    await page.locator('#remember-input').fill('Storyline rule: always seal release notes before handing off to QA.')
    await page.getByRole('button', { name: /^Save$/i }).first().click()
    await expect(page.getByTestId('memory-body')).toContainText('Storyline rule: always seal release notes')

    // Seed a second notebook so the always-visible Notebook Pill Bar renders with >1 notebook
    await seedMemory(request, {
      memory: 'e2e-ops-nb',
      text: 'Production deploys require a clean smoke check and rollback tag.'
    })
    await page.reload()

    const pillBar = page.getByTestId('notebook-pill-bar')
    await expect(pillBar).toBeVisible()
    await pillBar.getByRole('button', { name: /e2e story nb/i }).click()
    await expect(page.getByTestId('memory-body')).toContainText('Storyline rule: always seal release notes')

    // 4. Prose-first MemoryTree: memory-body MUST sit strictly ABOVE memory-market-footer
    const bodyBox = await page.getByTestId('memory-body').boundingBox()
    const mktBox = await page.getByTestId('memory-market-footer').boundingBox()
    expect(bodyBox, 'memory-body bounding box missing').not.toBeNull()
    expect(mktBox, 'memory-market-footer bounding box missing').not.toBeNull()
    expect(
      bodyBox!.y,
      `Expected memory-body (y=${bodyBox!.y}) above memory-market-footer (y=${mktBox!.y})`
    ).toBeLessThan(mktBox!.y)

    // Progressive Git disclosure button ("Git ▾") expands branch controls cleanly
    const gitToggle = page.getByTestId('memory-git-toggle')
    if (await gitToggle.isVisible()) {
      await gitToggle.click()
      await expect(page.getByLabel('Switch branch')).toBeVisible()
      await expect(page.getByRole('button', { name: /\+ Branch/i })).toBeVisible()
    }

    // 5. Seal e2e-story-nb -> "Test" button in MemoryTree jumps directly to scoped Playground
    const sealBtn = page.getByRole('button', { name: /Seal now/i }).first()
    if (await sealBtn.isVisible()) {
      await sealBtn.click()
      await expect(page.locator('.toast')).toContainText(/Sealed/i)
    }
    await page.getByTestId('memory-test-playground-btn').click()
    await expect(page).toHaveURL(/\/playground/)

    // 6. Ask in Playground -> click "Inspect & tamper-test ->" -> Verify -> Tamper demo banner
    await page.locator('#pg-chat-question').fill('What is the storyline rule for release notes?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()
    const tamperJumpBtn = page.getByTestId('turn-inspect-tamper-btn').first()
    await expect(tamperJumpBtn).toBeVisible()
    await tamperJumpBtn.click()
    await expect(page).toHaveURL(/\/verify\//)
    await expect(page.locator('.ok-title')).toContainText(/Verified|Saved locally/i)
    await page.getByRole('button', { name: /Tamper 1 byte/i }).click()
    await expect(page.getByTestId('tamper-demo-banner')).toBeVisible()
    await expect(page.getByTestId('tamper-demo-banner')).toContainText(/Tamper demo active/i)
    await page.getByRole('button', { name: /Restore original/i }).click()
    await expect(page.getByTestId('tamper-demo-banner')).toHaveCount(0)

    // 7. Market zero-hub Launchpad switches cleanly to My Packs
    await page.goto('/market')
    const launchpad = page.getByTestId('market-launchpad')
    await expect(launchpad).toBeVisible()
    await page.getByTestId('market-launchpad-my-packs-btn').click()
    await expect(page.getByRole('tab', { name: /My Packs/i })).toHaveAttribute('aria-selected', 'true')

    // 8. Zero horizontal overflow on desktop & mobile
    await page.goto('/')
    await assertNoHorizontalOverflow(page, 'storyline-desktop')
    await page.setViewportSize({ width: 390, height: 844 })
    await assertNoHorizontalOverflow(page, 'storyline-mobile')

    guard.assertClean()
  })
})
