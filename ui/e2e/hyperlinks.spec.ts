import { expect, test } from '@playwright/test'

test.describe('Nektar Memory Hyperlinks — Thorough E2E & Adversarial Suite', () => {
  test('deep links /m/<shard>/<seq>?receipt=&cite=, highlights cited quote, navigates wiki links & Back/Forward, and bridges /v1/verify', async ({
    page,
    request
  }) => {
    const errors: string[] = []
    page.on('pageerror', (err) => errors.push(`pageerror: ${err.message}`))
    page.on('console', (msg) => {
      if (msg.type() === 'error') errors.push(`console.error: ${msg.text()}`)
    })

    // 1. Seed target memory + linking memory referencing [[refund-policy#1]]
    const r1 = await request.post('/mcp', {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' },
      data: {
        jsonrpc: '2.0',
        id: 'hl-rem-1',
        method: 'tools/call',
        params: {
          name: 'remember',
          arguments: {
            memory: 'refund-policy',
            text: 'Enterprise accounts qualify for a 45-day full refund with ticket approval.'
          }
        }
      }
    })
    expect(r1.ok()).toBeTruthy()

    const r2 = await request.post('/mcp', {
      headers: { 'Content-Type': 'application/json', Accept: 'application/json, text/event-stream' },
      data: {
        jsonrpc: '2.0',
        id: 'hl-rem-2',
        method: 'tools/call',
        params: {
          name: 'remember',
          arguments: {
            memory: 'support-guide',
            text: 'Before approving credits, verify eligibility against [[refund-policy#1]].'
          }
        }
      }
    })
    expect(r2.ok()).toBeTruthy()

    // 2. Mint a real grounded receipt citing refund-policy#1
    const gaRes = await request.post('/v1/playground/ask', {
      headers: { 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' },
      data: {
        question: 'What is the enterprise refund window?',
        mode: 'local',
        scope: 'all'
      }
    })
    expect(gaRes.ok()).toBeTruthy()
    const gaBody = (await gaRes.json()) as {
      grounded?: boolean
      receiptToken?: string
      linkedAnswer?: string
    }
    expect(gaBody.grounded).toBe(true)
    expect(gaBody.receiptToken).toMatch(/^nektarr1\./)
    expect(gaBody.linkedAnswer).toContain('/m/refund-policy/1?')

    const tok = gaBody.receiptToken!

    // 3. Direct Memory Hyperlink landing with citation context + highlighted quote + backlink
    await page.setViewportSize({ width: 1440, height: 900 })
    await page.goto(`/m/refund-policy/1?receipt=${encodeURIComponent(tok)}&cite=1`)

    await expect(page.getByTestId('citation-context-banner')).toBeVisible()
    await expect(page.getByTestId('citation-context-banner')).toContainText('Claim #1')
    await expect(page.getByTestId('cited-quote-mark')).toBeVisible()
    await expect(page.getByTestId('memory-body')).toContainText('45-day full refund')

    // Reload persistence: refreshing browser MUST keep us on refund-policy#1 with citation banner!
    await page.reload()
    await expect(page.getByTestId('citation-context-banner')).toBeVisible()
    await expect(page.getByTestId('cited-quote-mark')).toBeVisible()

    // Mobile viewport check: zero horizontal overflow on Citation Banner + MemoryTree
    await page.setViewportSize({ width: 390, height: 844 })
    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth)
    expect(overflow).toBeLessThanOrEqual(2)
    await page.setViewportSize({ width: 1440, height: 900 })

    // Backlinks section should list support-guide#1
    const backlinks = page.getByTestId('memory-backlinks')
    await expect(backlinks).toBeVisible()
    await expect(backlinks).toContainText('support-guide#1')

    // 4. Click backlink -> navigates to /m/support-guide/1 with clickable [[refund-policy#1]] wiki chip
    await backlinks.getByRole('button', { name: /support-guide#1/ }).click()
    await expect(page).toHaveURL(/\/m\/support-guide\/1/)
    const wikiChip = page.getByTestId('wiki-memory-link')
    await expect(wikiChip).toBeVisible()
    await expect(wikiChip).toHaveText('refund-policy#1')

    // Click wiki chip -> jumps back to /m/refund-policy/1, then browser Back/Forward work cleanly
    await wikiChip.click()
    await expect(page).toHaveURL(/\/m\/refund-policy\/1/)
    await page.goBack()
    await expect(page).toHaveURL(/\/m\/support-guide\/1/)
    await expect(page.getByTestId('memory-body')).toContainText('Before approving credits')
    await page.goForward()
    await expect(page).toHaveURL(/\/m\/refund-policy\/1/)

    // 5. Copy Link menu exposes all link formats
    await page.getByTestId('copy-memory-link-btn').click()
    const menu = page.getByTestId('copy-memory-link-menu')
    await expect(menu).toBeVisible()
    await expect(menu).toContainText('/m/refund-policy/1')
    await expect(menu).toContainText('[[refund-policy#1]]')

    // 6. Safe action deep link (?action=edit) pre-opens editor without mutating state
    await page.goto('/m/refund-policy/1?action=edit')
    await expect(page.locator('#mem-edit-text')).toBeVisible()
    await expect(page.locator('#mem-edit-text')).toHaveValue(/45-day full refund/)

    // 7. Standalone /v1/verify/{tok} -> "Open in Memory ->" lands straight on the fragment in Dashboard
    await page.goto(`/v1/verify/${encodeURIComponent(tok)}`)
    const openLink = page.getByRole('link', { name: /Open in Memory/ }).first()
    await expect(openLink).toBeVisible()
    await openLink.click()
    await expect(page).toHaveURL(/\/m\/refund-policy\/1\?/)
    await expect(page.getByTestId('citation-context-banner')).toBeVisible()

    // 8. "Inspect receipt ->" in Citation Banner jumps to /verify/<tok>, and Back returns to /m/refund-policy/1
    await page.getByTestId('citation-context-banner').getByRole('button', { name: /Inspect receipt/ }).click()
    await expect(page).toHaveURL(new RegExp(`/verify/${tok.replace('.', '\\.')}`))
    await page.goBack()
    await expect(page).toHaveURL(/\/m\/refund-policy\/1\?/)

    expect(errors).toEqual([])
  })

  test('hydrates older fragments outside top-60 feed, supports nested slash shards, multi-revision diff & ?action=test, and iframe click-to-memory', async ({
    page,
    request
  }) => {
    const errors: string[] = []
    page.on('pageerror', (err) => errors.push(`pageerror: ${err.message}`))
    page.on('console', (msg) => {
      if (msg.type() === 'error') errors.push(`console.error: ${msg.text()}`)
    })

    const remember = async (shard: string, text: string, extra?: Record<string, unknown>) => {
      const res = await request.post('/v1/remember', {
        headers: { 'Content-Type': 'application/json', 'X-Nektar-CSRF': '1' },
        data: { shard, text, ...extra }
      })
      expect(res.ok()).toBeTruthy()
      return (await res.json()) as { seq: number; commitHash?: string }
    }

    // 1. Seed an older fragment + nested slash shard + 2-revision chain + XSS stress memory
    await remember('legacy-sla', 'Legacy SLA guarantees 99.95% uptime for tier-one clusters.')
    await remember('bought/mainnet-v1', 'Purchased alpha signal: mempool throughput hit 42k tx/s.')
    const v1 = await remember('versioned-doc', 'API rate limit is 60 requests per minute.')
    await remember('versioned-doc', 'API rate limit is 120 requests per minute for enterprise.', {
      supersedes: v1.seq,
      commitMessage: 'raise enterprise rate limit'
    })
    await remember(
      'xss-check',
      '<img src=x onerror="window.__nektarXss=1"> Always cross-check [[legacy-sla#1]].'
    )

    // 2. Push legacy-sla#1 & bought/mainnet-v1#1 completely out of top-60 feed with 65 newer fragments!
    for (let i = 1; i <= 65; i++) {
      await remember('bulk-filler', `Filler pagination item #${i} for eviction check.`)
    }

    await page.setViewportSize({ width: 1440, height: 900 })

    // 3. Direct deep link to older fragment outside top-60 feed MUST hydrate via /v1/memory-fragment!
    await page.goto('/m/legacy-sla/1')
    await expect(page.getByTestId('memory-body')).toContainText('99.95% uptime for tier-one clusters')
    await page.reload()
    await expect(page.getByTestId('memory-body')).toContainText('99.95% uptime for tier-one clusters')

    // 4. Direct deep link to nested slash shard outside top-60 feed MUST hydrate cleanly!
    await page.goto('/m/bought/mainnet-v1/1')
    await expect(page.getByTestId('memory-body')).toContainText('mempool throughput hit 42k tx/s')

    // 5. Multi-revision ?action=diff&from=1&to=2 opens Compare diff panel automatically!
    await page.goto('/m/versioned-doc/2?action=diff&from=1&to=2')
    await expect(page.getByRole('region', { name: /Diff comparing v1 to v2/ })).toBeVisible()

    // 6. ?action=test lands in Playground Test Chat scoped to versioned-doc!
    await page.goto('/m/versioned-doc/2?action=test')
    await expect(page.getByTestId('playground-workbench')).toBeVisible()
    await expect(page.getByTestId('playground-scoped-memory')).toContainText('versioned doc')

    // Ask inside scoped Playground and click the underlined phrase INSIDE the SEP-1865 iframe!
    await page.locator('#pg-chat-question').fill('What is the enterprise API rate limit?')
    await page.getByRole('button', { name: 'Test memory', exact: true }).click()
    const iframe = page.getByTestId('mcp-app-frame').first()
    await expect(iframe).toHaveAttribute('data-ready', 'true')
    const guest = page.frameLocator('[data-testid="mcp-app-frame"]').first()
    await guest.locator('.v-phrase').first().click()

    // Clicking inside the sandboxed SEP-1865 iframe must jump directly to /m/versioned-doc/2 with Citation Banner
    // AND a single Browser Back must return cleanly to /playground (no duplicate pushState entry)!
    await expect(page).toHaveURL(/\/m\/versioned-doc\/2\?receipt=nektarr1\./)
    await expect(page.getByTestId('citation-context-banner')).toBeVisible()
    await expect(page.getByTestId('cited-quote-mark')).toBeVisible()
    await page.goBack()
    await expect(page).toHaveURL(/\/m\/versioned-doc\/2\?action=test|\/playground/)

    // 7. XSS safety & unknown-action hardening on hostile URL + prose
    await page.goto(
      '/m/xss-check/1?quote=%3Cscript%3Ewindow.__nektarXss%3D2%3C/script%3E&action=delete'
    )
    await expect(page.getByTestId('memory-body')).toContainText('<img src=x onerror=')
    const xssFired = await page.evaluate(() => (window as unknown as { __nektarXss?: unknown }).__nektarXss)
    expect(xssFired).toBeUndefined()
    // Wiki chip inside hostile prose still navigates safely to older hydrated legacy-sla#1!
    await page.getByTestId('wiki-memory-link').click()
    await expect(page).toHaveURL(/\/m\/legacy-sla\/1/)
    await expect(page.getByTestId('memory-body')).toContainText('99.95% uptime')

    // Assert zero console/page errors across all normal & adversarial flows before intentional 404 probe.
    expect(errors).toEqual([])

    // 8. Missing fragment fails cleanly with user toast and zero uncaught pageerrors
    const pageErrors: string[] = []
    page.on('pageerror', (err) => pageErrors.push(err.message))
    await page.goto('/m/does-not-exist-anywhere/999')
    await expect(page.locator('.toast')).toContainText(/not found/i)
    expect(pageErrors).toEqual([])
  })
})
