import type { MarketQuoteEntry } from './types'

interface OrderBookFilterOptions {
  selectedHub: string
  policyFilterOn: boolean
  searchQuery: string
  includeMyAsks?: boolean
  extraSearchText?: (q: MarketQuoteEntry) => string
  limit?: number
}

interface OrderBookView {
  visibleBids: MarketQuoteEntry[]
  visibleOffers: MarketQuoteEntry[]
  externalOffersCount: number
  myAsksCount: number
  hiddenBidsCount: number
  hiddenOffersCount: number
  hiddenTotalCount: number
  bestBidPrice: number
  bestAskPrice: number
  spreadLabel: string
  spreadCrossed: boolean
  maxBookPrice: number
}

function matchesSearch(
  q: MarketQuoteEntry,
  query: string,
  extraSearchText?: (entry: MarketQuoteEntry) => string
): boolean {
  if (!query) return true
  const extra = extraSearchText ? extraSearchText(q) : ''
  const haystack = `${q.title} ${q.domain} ${q.hubName} ${q.counterparty} ${(q.policyReasons ?? []).join(' ')} ${extra}`.toLowerCase()
  return haystack.includes(query)
}

export function computeOrderBookView(
  rawBids: MarketQuoteEntry[],
  rawOffers: MarketQuoteEntry[],
  opts: OrderBookFilterOptions
): OrderBookView {
  const query = opts.searchQuery.trim().toLowerCase()
  const limit = opts.limit ?? 12
  const includeMyAsks = opts.includeMyAsks ?? false

  const scopedBids = rawBids.filter((q) => {
    if (opts.selectedHub !== 'all' && q.hubUrl !== opts.selectedHub) return false
    return matchesSearch(q, query, opts.extraSearchText)
  })

  const scopedOffers = rawOffers.filter((q) => {
    if (opts.selectedHub !== 'all' && q.side !== 'my_ask' && q.hubUrl !== opts.selectedHub) return false
    return matchesSearch(q, query, opts.extraSearchText)
  })

  const externalScoped = scopedOffers.filter((q) => q.side !== 'my_ask')
  const myAsksScoped = scopedOffers.filter((q) => q.side === 'my_ask')
  const myAsksCount = myAsksScoped.length

  const hiddenBidsCount = scopedBids.filter((q) => !q.policyMatch).length
  const hiddenOffersCount = externalScoped.filter((q) => !q.policyMatch).length
  const hiddenTotalCount = hiddenBidsCount + hiddenOffersCount

  const filteredExternal = opts.policyFilterOn ? externalScoped.filter((q) => q.policyMatch) : externalScoped
  const externalOffersCount = filteredExternal.length

  const visibleBids = (opts.policyFilterOn ? scopedBids.filter((q) => q.policyMatch) : scopedBids).slice(0, limit)
  const orderedOffers = includeMyAsks ? [...filteredExternal, ...myAsksScoped] : filteredExternal
  const visibleOffers = orderedOffers.slice(0, limit)

  const bestBidPrice = visibleBids.length > 0 ? Math.max(...visibleBids.map((b) => b.priceSats)) : 0
  const askPool = filteredExternal.length > 0 ? filteredExternal : myAsksScoped
  const bestAskPrice = askPool.length > 0 ? Math.min(...askPool.map((o) => o.priceSats)) : 0

  let spreadLabel = '—'
  let spreadCrossed = false
  if (bestBidPrice > 0 && bestAskPrice > 0) {
    if (bestBidPrice >= bestAskPrice) {
      spreadCrossed = true
      spreadLabel = `Crossed +${(bestBidPrice - bestAskPrice).toLocaleString()}s`
    } else {
      spreadLabel = `${(bestAskPrice - bestBidPrice).toLocaleString()}s`
    }
  }

  const maxBookPrice = Math.max(
    100,
    ...visibleBids.map((q) => q.priceSats),
    ...visibleOffers.map((q) => q.priceSats)
  )

  return {
    visibleBids,
    visibleOffers,
    externalOffersCount,
    myAsksCount,
    hiddenBidsCount,
    hiddenOffersCount,
    hiddenTotalCount,
    bestBidPrice,
    bestAskPrice,
    spreadLabel,
    spreadCrossed,
    maxBookPrice
  }
}

export function computeDepthWidthPct(priceSats: number, maxBookPrice: number): number {
  if (maxBookPrice <= 0) return 10
  return Math.max(8, Math.min(100, Math.round((priceSats / maxBookPrice) * 100)))
}

export function formatPolicyViolationLabel(violatedRules: string[] | null | undefined, maxPerDeal: number): string {
  const first = (violatedRules ?? [])[0]
  if (!first) return 'Outside policy'
  switch (first) {
    case 'nektar-forbid-untrusted-sandbox':
      return 'New seller (>50s cap)'
    case 'nektar-forbid-slashed-seller':
      return 'Slashed seller'
    case 'nektar-forbid-spend-cap':
      return `Over ${maxPerDeal.toLocaleString()}s cap`
    case 'nektar-forbid-daily-cap':
      return 'Over daily cap'
    case 'nektar-forbid-outside-domains':
      return 'Outside domains'
    case 'nektar-forbid-unsealed':
      return 'Unsealed draft'
    case 'nektar-forbid-kill-switch':
      return 'Trading paused'
    case 'nektar-forbid-role':
      return 'Role disabled'
    default:
      return 'Outside policy'
  }
}
