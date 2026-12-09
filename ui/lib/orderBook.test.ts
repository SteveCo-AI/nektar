import test from 'node:test'
import assert from 'node:assert/strict'
import { computeOrderBookView, formatPolicyViolationLabel } from './orderBook.ts'
import type { MarketQuoteEntry } from './types.ts'

function makeQuote(overrides: Partial<MarketQuoteEntry> & Pick<MarketQuoteEntry, 'id' | 'side' | 'priceSats'>): MarketQuoteEntry {
  return {
    domain: 'postgres',
    title: overrides.id,
    hubName: 'Testnet Hub',
    hubUrl: 'https://testnet.nektar.run',
    counterparty: 'alice@nektar.run',
    relevantToShelf: true,
    policyScore: 85,
    policyMatch: true,
    withinPolicyCap: true,
    matchesPolicyDomain: true,
    policyReasons: [],
    violatedRules: [],
    ...overrides
  }
}

test('computeOrderBookView hides my_ask by default and never slices out external offers', () => {
  const myAsks = Array.from({ length: 15 }, (_, i) =>
    makeQuote({ id: `my-${i}`, side: 'my_ask', priceSats: 50, title: `My Shelf ${i}`, counterparty: 'You' })
  )
  const external = [
    makeQuote({ id: 'ext-1', side: 'ask', priceSats: 120, title: 'Postgres 16 Lock Runbook' }),
    makeQuote({
      id: 'ext-new',
      side: 'ask',
      priceSats: 80,
      title: 'EU AI Act Checklist',
      policyMatch: false,
      violatedRules: ['nektar-forbid-untrusted-sandbox']
    })
  ]

  const defaultView = computeOrderBookView([], [...myAsks, ...external], {
    selectedHub: 'all',
    policyFilterOn: true,
    searchQuery: '',
    limit: 12
  })

  assert.equal(defaultView.myAsksCount, 15)
  assert.equal(defaultView.externalOffersCount, 1)
  assert.equal(defaultView.hiddenOffersCount, 1)
  assert.deepEqual(
    defaultView.visibleOffers.map((o) => o.id),
    ['ext-1']
  )

  const withMyAsks = computeOrderBookView([], [...myAsks, ...external], {
    selectedHub: 'all',
    policyFilterOn: false,
    searchQuery: '',
    includeMyAsks: true,
    limit: 12
  })

  assert.equal(withMyAsks.visibleOffers.length, 12)
  assert.equal(withMyAsks.visibleOffers[0]?.id, 'ext-1')
  assert.equal(withMyAsks.visibleOffers[1]?.id, 'ext-new')
  assert.equal(withMyAsks.visibleOffers[2]?.side, 'my_ask')
})

test('computeOrderBookView searches extra preview text and formats sandbox violation labels', () => {
  const offer = makeQuote({ id: 'ext-pg', side: 'ask', priceSats: 90, title: 'DB Ops' })
  const view = computeOrderBookView([], [offer], {
    selectedHub: 'all',
    policyFilterOn: true,
    searchQuery: 'pg_locks',
    extraSearchText: (q) => (q.id === 'ext-pg' ? 'Covers pg_locks deadlock triage' : '')
  })

  assert.equal(view.visibleOffers.length, 1)
  assert.equal(formatPolicyViolationLabel(['nektar-forbid-untrusted-sandbox'], 250), 'New seller (>50s cap)')
  assert.equal(formatPolicyViolationLabel(['nektar-forbid-slashed-seller'], 250), 'Slashed seller')
})
