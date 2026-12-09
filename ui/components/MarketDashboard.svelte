<script lang="ts">
  import type {
    ActivePolicySummary,
    BoxCatalogItem,
    CedarDecision,
    ClaimableMatch,
    HubCatalogEntry,
    MarketQuoteEntry,
    NetworkOffer,
    OfferProbeResult,
    PolicySortPreference,
    RealDealPoint,
    RecentBuyAudit,
    State
  } from '../lib/types'
  import { evaluateCedarPolicy } from '../lib/cedar'
  import { canSignWithBrc100 } from '../lib/custodyZk'
  import { buildNotebooks, isInternalToolRecord } from '../lib/graph'
  import { computeDepthWidthPct, computeOrderBookView, formatPolicyViolationLabel } from '../lib/orderBook'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import {
    formatFreshnessLabel,
    formatRightsLabel,
    normalizeFreshnessOption,
    normalizeRightsOption
  } from '../lib/diff'
  import { firstLine, fmtSats, prettyMemoryName, shortHash, shortSha } from '../lib/format'
  import MarketOfferTrustDrawer from './MarketOfferTrustDrawer.svelte'

  interface Props {
    s: State
    boxes: BoxCatalogItem[]
    anchoring: boolean
    highlightShard?: string
    onAnchorShard: (shard: string) => Promise<void>
    onOpenMemory: (shard: string, seq?: number) => void
    onOpenPolicySettings: () => void
    onOpenWalletSheet: () => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    boxes,
    anchoring,
    highlightShard = '',
    onAnchorShard,
    onOpenMemory,
    onOpenPolicySettings,
    onOpenWalletSheet,
    onRefresh,
    onToast
  }: Props = $props()

  // Non-custodial BRC-100 action-level signing gate (browsing & Inspect stay 100% free)
  const brc100Gate = $derived(canSignWithBrc100(s.treasury.brc100, s.network))
  let brc100Prompt = $state<{ action: string; reason: string } | null>(null)
  $effect(() => {
    if (brc100Gate.allowed) brc100Prompt = null
  })

  function requireBrc100(action: string): boolean {
    if (brc100Gate.allowed) {
      brc100Prompt = null
      return true
    }
    brc100Prompt = {
      action,
      reason:
        brc100Gate.reason ??
        'BRC-100 Desktop Wallet required to sign — browse freely or connect 127.0.0.1:3321.'
    }
    return false
  }

  // Primary Market view state (Offers Master-Detail | Buyer Bids | Real Deals)
  let bookTab = $state<'offers' | 'bids' | 'deals'>('offers')
  let policyFilterOn = $state(true)
  let includeMyAsks = $state(false)
  let bookSearch = $state('')
  let hoveredDealId = $state<string | null>(null)
  let recentBuy = $state<RecentBuyAudit | null>(null)
  let probedByOfferId = $state<Record<string, OfferProbeResult>>({})
  let mobileInspectorOpen = $state(false)
  let showMutedSellers = $state(false)
  let ratingBusyId = $state<string | null>(null)
  let ratedDeals = $state<Record<string, 'useful' | 'misleading'>>({})

  // On-demand Cedar Policy tuner (collapsed by default so Market stays in focus)
  let policyDrawerOpen = $state(false)
  let polMaxDeal = $state('250')
  let polDomains = $state('postgres, sre, compliance')
  let polBusy = $state(false)

  // Offer Inspector & Bid fulfillment state
  let inspectedOfferId = $state<string | null>(null)
  let pendingOverrideOfferId = $state<string | null>(null)
  let pendingOverrideDecision = $state<CedarDecision | null>(null)
  let pendingOverrideWantId = $state<string | null>(null)
  let pendingOverrideClaimId = $state<string | null>(null)

  // Lower Workspace Dock state (My Shelf · Standing Bids · Tools)
  let dockTab = $state<'shelf' | 'standing' | 'tools'>('shelf')
  let shelfFilter = $state<'all' | 'live' | 'local'>('all')

  // Top action drawers (+ Add hub, + Post bid)
  let addHubOpen = $state(false)
  let newHubUrl = $state('')
  let addHubBusy = $state(false)

  let postReqOpen = $state(false)
  let reqQuery = $state('')
  let reqMaxSats = $state('180')
  let reqBusy = $state(false)

  // My Shelf inline condition editor
  let editingShard = $state<string | null>(null)
  let editPrice = $state('150')
  let editQueryPrice = $state('15')
  let editRights = $state<'inference_only' | 'distill_resellable'>('inference_only')
  let editFreshness = $state<'ephemeral' | 'versioned' | 'evergreen'>('versioned')
  let editDomains = $state('')
  let editDescription = $state('')
  let editPreviewSample = $state('')
  let previewReviewNote = $state('')
  let suggestBusy = $state(false)
  let shelfBusyShard = $state<string | null>(null)

  // Inline execution drawers for Offers, Claimable Matches, Open Wants & WASM Tools
  let acquireBusyId = $state<string | null>(null)
  let activeClaimId = $state<string | null>(null)
  let claimDraft = $state('')
  let claimVerdict = $state('clean')
  let claimRedactions = $state(0)
  let claimBusy = $state(false)

  let activeWantId = $state<string | null>(null)
  let wantReplyText = $state('')
  let wantReplyPrice = $state('80')
  let wantBusy = $state(false)

  let activeBoxName = $state<string | null>(null)
  let boxInput = $state('{"age": 42}')
  let boxBusy = $state(false)
  let boxErr = $state('')
  let boxResult = $state<{ output?: string; token?: string; paidSats?: number } | null>(null)

  $effect(() => {
    if (highlightShard) {
      dockTab = 'shelf'
      openShelfEdit(highlightShard, true)
    }
  })

  const notebooks = $derived(buildNotebooks(s))
  const listedByShard = $derived.by(() => {
    const m = new Map<string, State['market'][number]>()
    for (const l of s.market ?? []) m.set(l.shard, l)
    return m
  })

  const offerById = $derived.by(() => {
    const m = new Map<string, NetworkOffer>()
    for (const o of s.networkOffers ?? []) m.set(o.id, o)
    return m
  })

  const claimById = $derived.by(() => {
    const m = new Map<string, ClaimableMatch>()
    for (const c of s.claimable ?? []) {
      const id = c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`
      m.set(id, c)
    }
    return m
  })

  const wantById = $derived.by(() => {
    const m = new Map<string, NonNullable<State['net']['unmatchedWants']>[number]>()
    for (const w of s.net.unmatchedWants ?? []) m.set(w.wantId, w)
    return m
  })

  const book = $derived(s.marketBook)
  const activePolicy = $derived.by<ActivePolicySummary>(() => {
    const ap = book?.activePolicy
    if (!ap) {
      return {
        policyId: 'pol-standard',
        policyHash: '',
        roles: ['buyer', 'seller'],
        domains: ['postgres', 'sre', 'compliance'],
        maxPerDeal: s.treasury.perDealCapSats ?? 250,
        maxPerDay: s.treasury.dailyCapSats ?? 20000,
        zeroConfMax: 1000,
        sortPreference: 'policy_fit',
        piiScrubMode: 'redact',
        requireAnchored: true,
        killSwitch: Boolean(s.autonomy?.killSwitch),
        cedarDsl: ''
      }
    }
    return {
      ...ap,
      roles: Array.isArray(ap.roles) ? ap.roles : [],
      domains: Array.isArray(ap.domains) ? ap.domains : []
    }
  })

  const spentToday = $derived(s.treasury.spendGuard?.spentToday ?? s.treasury.dailySpent ?? 0)

  function evalOfferCedar(o: NetworkOffer): CedarDecision {
    const rep = o.reputation
    const sellerBlocked = rep?.trustTier === 'blocked'
    const sellerTrusted = !sellerBlocked && Boolean(rep?.trustTier === 'trusted' || (rep?.directDeals ?? 0) > 0 || o.hasBond)
    return evaluateCedarPolicy(activePolicy, {
      action: 'buy_capsule',
      priceSats: o.priceSats,
      spentToday,
      domain: o.domain,
      sealed: o.sealed,
      sellerTrusted,
      sellerBlocked
    })
  }

  function evalBidCedar(domain: string, rewardSats: number): CedarDecision {
    return evaluateCedarPolicy(activePolicy, {
      action: 'fill_bid',
      priceSats: rewardSats,
      spentToday,
      domain,
      sealed: true
    })
  }

  const summary = $derived(
    book?.summary ?? {
      listedCount: (s.market ?? []).filter((l) => l.active).length,
      totalNotebooks: notebooks.length,
      shelfMinAsk: 0,
      shelfMaxAsk: 0,
      shelfMedianAsk: 0,
      allMinAsk: 0,
      allMaxAsk: 0,
      matchingBidsCount: (s.claimable ?? []).length,
      compliantOffersCount: 0,
      totalEarnedSats: (s.market ?? []).reduce((a, l) => a + l.earned, 0),
      totalSpentSats: 0,
      netSats: (s.market ?? []).reduce((a, l) => a + l.earned, 0),
      activeOffers: (s.networkOffers ?? []).length,
      openRequests: (s.claimable ?? []).length + (s.net.unmatchedWants ?? []).length,
      onlineHubs: (s.hubs ?? []).filter((h) => h.connected).length
    }
  )

  const rawBids = $derived<MarketQuoteEntry[]>(book?.bids ?? (book?.quotes ?? []).filter((q) => q.side === 'bid'))
  const rawOffers = $derived<MarketQuoteEntry[]>(book?.offers ?? (book?.quotes ?? []).filter((q) => q.side !== 'bid'))
  const myDeals = $derived<RealDealPoint[]>(book?.myDeals ?? [])
  const mutedSellers = $derived<string[]>(book?.mutedSellers ?? [])

  const orderBookView = $derived(
    computeOrderBookView(rawBids, rawOffers, {
      selectedHub: 'all',
      policyFilterOn,
      searchQuery: bookSearch,
      includeMyAsks,
      extraSearchText: (q) => {
        const o = offerById.get(q.id)
        return o ? `${o.summary} ${o.previewSample ?? ''}` : ''
      },
      limit: 24
    })
  )

  const selectedOffer = $derived.by<NetworkOffer | null>(() => {
    if (inspectedOfferId) {
      const exact = offerById.get(inspectedOfferId)
      if (exact && orderBookView.visibleOffers.some((q) => q.id === exact.id)) return exact
      if (exact && recentBuy?.offerId === exact.id) return exact
    }
    for (const q of orderBookView.visibleOffers) {
      if (q.side !== 'my_ask') {
        const found = offerById.get(q.id)
        if (found) return found
      }
    }
    return null
  })

  const selectedOfferCedar = $derived(selectedOffer ? evalOfferCedar(selectedOffer) : null)
  const selectedOfferQuote = $derived(
    selectedOffer ? orderBookView.visibleOffers.find((q) => q.id === selectedOffer.id) ?? null : null
  )
  const selectedOfferOutOfPolicy = $derived(
    Boolean(
      selectedOffer &&
        (selectedOfferCedar?.decision === 'DENY' || (selectedOfferQuote && !selectedOfferQuote.policyMatch))
    )
  )
  const selectedOfferNeedsOverride = $derived(
    Boolean(selectedOffer && pendingOverrideOfferId === selectedOffer.id)
  )
  const selectedOfferUnlocked = $derived(
    selectedOffer && recentBuy?.offerId === selectedOffer.id ? recentBuy : null
  )

  const activeDeal = $derived<RealDealPoint | null>(
    (hoveredDealId ? myDeals.find((d) => d.id === hoveredDealId) : null) ??
      myDeals[myDeals.length - 1] ??
      null
  )

  // My Real Deals SVG geometry (zero-centered +/- sats bars)
  const W = 960
  const H = 224
  const D_PAD_L = 20
  const D_PAD_R = 60
  const D_PAD_T = 20
  const D_PAD_B = 28
  const D_PLOT_W = W - D_PAD_L - D_PAD_R
  const D_PLOT_H = H - D_PAD_T - D_PAD_B

  const dealsGeom = $derived.by(() => {
    const list = myDeals.slice(-16)
    const midY = D_PAD_T + D_PLOT_H / 2
    const maxAbs = Math.max(50, ...list.map((d) => Math.abs(d.deltaSats)))
    const niceAbs = Math.ceil(maxAbs / 50) * 50
    const slotW = list.length > 0 ? D_PLOT_W / Math.max(list.length, 4) : D_PLOT_W / 4
    const barW = Math.min(38, Math.max(14, slotW * 0.48))
    const bars = list.map((d, i) => {
      const cx = D_PAD_L + slotW * i + slotW / 2
      const mag = (Math.abs(d.deltaSats) / niceAbs) * (D_PLOT_H / 2 - 8)
      const h = Math.max(6, mag)
      const y = d.deltaSats >= 0 ? midY - h : midY
      return { d, cx, x: cx - barW / 2, y, w: barW, h }
    })
    return { bars, midY, niceAbs }
  })

  // Lower Workspace Dock data (strictly zero network Offers or Buyer Bids)
  const shelfRows = $derived.by(() => {
    return notebooks
      .map((nb) => {
        const listing = listedByShard.get(nb.id) ?? null
        const frags = (s.feed ?? []).filter((f) => f.shard === nb.id && !isInternalToolRecord(f))
        const anchored = frags.some((f) => Boolean(f.settled || f.anchorTxid))
        return { nb, listing, frags, anchored }
      })
      .filter((row) => {
        if (shelfFilter === 'live') return Boolean(row.listing?.active)
        if (shelfFilter === 'local') return !row.listing?.active
        return true
      })
  })

  const standingOrders = $derived(s.automation?.standingOrders ?? [])
  const scopedBoxes = $derived(boxes)

  function openPolicyDrawer() {
    if (!policyDrawerOpen) {
      polMaxDeal = String(activePolicy.maxPerDeal)
      polDomains = activePolicy.domains.join(', ')
    }
    policyDrawerOpen = !policyDrawerOpen
  }

  async function savePolicyPrefs(e?: Event, overrideSort?: PolicySortPreference) {
    e?.preventDefault()
    if (polBusy) return
    polBusy = true
    try {
      const maxPerDeal = Math.max(1, parseInt(polMaxDeal, 10) || activePolicy.maxPerDeal)
      const domains = overrideSort
        ? activePolicy.domains
        : polDomains
            .split(',')
            .map((d) => d.trim().toLowerCase())
            .filter(Boolean)
      const body: Record<string, unknown> = overrideSort
        ? { sortPreference: overrideSort }
        : { maxPerDeal, domains, sortPreference: activePolicy.sortPreference }
      if (s.network === 'main' || s.network === 'mainnet') {
        body.confirm = 'I_UNDERSTAND'
      }
      const r = await operatorFetch('POST', '/v1/policies', body, 'Update market policy')
      if (r && r.ok) {
        if (!overrideSort) {
          policyDrawerOpen = false
          onToast(`Policy updated · Cap ≤${fmtSats(maxPerDeal)}s`)
        }
        await onRefresh()
      }
    } finally {
      polBusy = false
    }
  }

  function jumpToShelfTerms(shard: string) {
    dockTab = 'shelf'
    shelfFilter = 'all'
    openShelfEdit(shard, true)
    const el = document.getElementById('market-workspace-dock')
    el?.scrollIntoView({ behavior: 'smooth', block: 'nearest' })
  }

  function openShelfEdit(shard: string, forceOpen = false) {
    if (!forceOpen && editingShard === shard) {
      editingShard = null
      return
    }
    const existing = listedByShard.get(shard)
    const price = existing?.priceSats ?? 150
    editingShard = shard
    editPrice = String(price)
    editQueryPrice = existing
      ? String(existing.queryPriceSats ?? 0)
      : String(Math.max(5, Math.round(price * 0.1)))
    editRights = normalizeRightsOption(existing?.usageRights)
    editFreshness = normalizeFreshnessOption(existing?.freshnessClass)
    editDomains = (existing?.domains ?? [shard]).join(', ')
    editDescription = existing?.description ?? ''
    editPreviewSample = existing?.previewSample ?? ''
    previewReviewNote = ''
  }

  async function suggestSafePreview(shard: string) {
    if (suggestBusy) return
    suggestBusy = true
    previewReviewNote = ''
    try {
      const r = await fetch(`/v1/market/listings/${encodeURIComponent(shard)}/suggest-preview`)
      const data = (await r.json().catch(() => ({}))) as {
        ok?: boolean
        description?: string
        previewSample?: string
        suggestedQueryPrice?: number
        skippedSecretFragments?: number
        error?: string
      }
      if (!r.ok || !data.ok) {
        onToast(data.error ?? 'Could not suggest preview', true)
        return
      }
      if (data.description) editDescription = data.description
      if (data.previewSample) editPreviewSample = data.previewSample
      if (!editQueryPrice || editQueryPrice === '0') {
        editQueryPrice = String(data.suggestedQueryPrice ?? 5)
      }
      previewReviewNote =
        (data.skippedSecretFragments ?? 0) > 0
          ? `Draft generated (${data.skippedSecretFragments} secret fragment(s) excluded). Review & edit before publishing.`
          : 'Scrubbed draft generated — review & edit before publishing (nothing broadcast yet).'
    } finally {
      suggestBusy = false
    }
  }

  async function toggleShelfLive(
    shard: string,
    anchored: boolean,
    currentListing: State['market'][number] | null
  ) {
    if (shelfBusyShard) return
    if (!currentListing?.active && !requireBrc100(`List ${prettyMemoryName(shard)} on Market`)) return
    shelfBusyShard = shard
    try {
      if (currentListing?.active) {
        const r = await operatorFetch(
          'PATCH',
          `/v1/market/listings/${encodeURIComponent(shard)}`,
          { active: false },
          'Pause listing'
        )
        if (r && r.ok) {
          onToast(`${prettyMemoryName(shard)} paused`)
          await onRefresh()
        }
      } else {
        if (!anchored) await onAnchorShard(shard)
        if (currentListing) {
          const r = await operatorFetch(
            'PATCH',
            `/v1/market/listings/${encodeURIComponent(shard)}`,
            { active: true },
            'Resume listing'
          )
          if (r && r.status === 409) {
            brc100Prompt = {
              action: `Resume ${prettyMemoryName(shard)}`,
              reason: brc100Gate.reason ?? 'Connect BRC-100 Desktop Wallet to sign.'
            }
            return
          }
          if (r && r.ok) {
            onToast(`${prettyMemoryName(shard)} is live on Market`)
            await onRefresh()
          }
        } else {
          const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
            memory: shard,
            domains: [shard],
            priceSats: 150,
            usageRights: 'inference_only',
            freshnessClass: 'versioned',
            active: true
          })
          if (r.status === 409) {
            brc100Prompt = {
              action: `List ${prettyMemoryName(shard)}`,
              reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign.'
            }
            return
          }
          if (r.ok && r.data.ok !== false) {
            onToast(`${prettyMemoryName(shard)} listed at 150 sats`)
            await onRefresh()
          } else {
            onToast(r.data.error ?? 'Could not list memory', true)
          }
        }
      }
    } finally {
      shelfBusyShard = null
    }
  }

  async function saveShelfTerms(e: Event, shard: string, anchored: boolean) {
    e.preventDefault()
    if (shelfBusyShard) return
    if (!requireBrc100(`Publish ${prettyMemoryName(shard)} terms`)) return
    shelfBusyShard = shard
    try {
      const priceSats = Math.max(1, parseInt(editPrice, 10) || 150)
      const queryPriceSats = Math.max(0, parseInt(editQueryPrice, 10) || 0)
      const domains = editDomains
        .split(',')
        .map((d) => d.trim())
        .filter(Boolean)
      const description = editDescription.trim()
      const previewSample = editPreviewSample.trim()
      if (!anchored) await onAnchorShard(shard)
      const existing = listedByShard.get(shard)
      if (existing) {
        const r = await operatorFetch(
          'PATCH',
          `/v1/market/listings/${encodeURIComponent(shard)}`,
          {
            priceSats,
            queryPriceSats,
            usageRights: editRights,
            freshnessClass: editFreshness,
            domains: domains.length > 0 ? domains : [shard],
            description,
            previewSample,
            active: true
          },
          'Update listing terms'
        )
        if (r && r.status === 409) {
          brc100Prompt = {
            action: `Publish ${prettyMemoryName(shard)}`,
            reason: brc100Gate.reason ?? 'Connect BRC-100 Desktop Wallet to sign.'
          }
          return
        }
        if (r && !r.ok) {
          const j = (await r.json().catch(() => ({}))) as { error?: string }
          onToast(j.error ?? 'Could not save listing terms', true)
          return
        }
        if (r && r.ok) {
          editingShard = null
          previewReviewNote = ''
          onToast(`Saved ${prettyMemoryName(shard)} · ${fmtSats(priceSats)} sats`)
          await onRefresh()
        }
      } else {
        const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
          memory: shard,
          domains: domains.length > 0 ? domains : [shard],
          priceSats,
          queryPriceSats,
          usageRights: editRights,
          freshnessClass: editFreshness,
          description,
          previewSample,
          active: true
        })
        if (r.status === 409) {
          brc100Prompt = {
            action: `List ${prettyMemoryName(shard)}`,
            reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign.'
          }
          return
        }
        if (r.ok && r.data.ok !== false) {
          editingShard = null
          onToast(`Listed ${prettyMemoryName(shard)} · ${fmtSats(priceSats)} sats`)
          await onRefresh()
        } else {
          onToast(r.data.error ?? 'Could not publish', true)
        }
      }
    } finally {
      shelfBusyShard = null
    }
  }

  async function removeShelfListing(shard: string) {
    if (shelfBusyShard) return
    shelfBusyShard = shard
    try {
      const r = await operatorFetch('DELETE', `/v1/market/listings/${encodeURIComponent(shard)}`, undefined, 'Unlist')
      if (r && r.ok) {
        editingShard = null
        onToast(`Unlisted ${prettyMemoryName(shard)}`)
        await onRefresh()
      }
    } finally {
      shelfBusyShard = null
    }
  }

  async function connectHub(e: Event) {
    e.preventDefault()
    const url = newHubUrl.trim()
    if (!url || addHubBusy) return
    addHubBusy = true
    try {
      const r = await operatorJSON<{ ok?: boolean; hubs?: HubCatalogEntry[]; error?: string }>(
        'POST',
        '/v1/hubs',
        { url },
        'Connect hub'
      )
      if (!r) return
      if (!r.ok) {
        onToast(r.data.error ?? 'Could not connect hub', true)
        return
      }
      const normalized = /^https?:\/\//i.test(url) ? url : `https://${url}`
      newHubUrl = ''
      addHubOpen = false
      onToast(`Connected hub ${normalized.replace(/^https?:\/\//, '')}`)
      await onRefresh()
    } finally {
      addHubBusy = false
    }
  }

  async function postBuyerRequest(e: Event) {
    e.preventDefault()
    const q = reqQuery.trim()
    if (!q || reqBusy) return
    if (!requireBrc100('Post standing buyer bid')) return
    reqBusy = true
    try {
      const maxSats = Math.max(1, parseInt(reqMaxSats, 10) || 150)
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/buyCapsule', {
        question: q,
        domains: ['general'],
        maxSats
      })
      if (r.status === 409) {
        brc100Prompt = {
          action: 'Post standing buyer bid',
          reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign.'
        }
        return
      }
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? 'Could not post request', true)
        return
      }
      reqQuery = ''
      postReqOpen = false
      dockTab = 'standing'
      onToast(`Posted buyer bid up to ${fmtSats(maxSats)} sats`)
      await onRefresh()
    } finally {
      reqBusy = false
    }
  }

  async function buyOffer(o: NetworkOffer, overridePolicy = false) {
    if (acquireBusyId) return
    const localCedar = evalOfferCedar(o)
    if (localCedar.decision === 'DENY' && !overridePolicy) {
      inspectedOfferId = o.id
      pendingOverrideOfferId = o.id
      pendingOverrideDecision = localCedar
      return
    }
    if (!requireBrc100(`Buy "${firstLine(o.title, 30)}" (${fmtSats(o.priceSats)}s)`)) return
    acquireBusyId = o.id
    try {
      const r = await operatorJSON<{
        ok?: boolean
        shard?: string
        seq?: number
        dealId?: string
        paymentTxid?: string
        priceSats?: number
        sellerPub?: string
        spvVerified?: boolean
        nmuGrade?: string
        previewText?: string
        truthNote?: string
        error?: string
        cedarDecision?: CedarDecision
      }>('POST', '/v1/market/acquire', { offerId: o.id, overridePolicy }, `Acquire ${firstLine(o.title, 30)}`)
      if (!r) return
      if (r.status === 409) {
        brc100Prompt = {
          action: `Buy "${firstLine(o.title, 30)}"`,
          reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign payment.'
        }
        return
      }
      if (r.status === 403 && r.data.cedarDecision) {
        inspectedOfferId = o.id
        pendingOverrideOfferId = o.id
        pendingOverrideDecision = r.data.cedarDecision
        return
      }
      if (!r.ok || !r.data.ok) {
        onToast(r.data.error ?? 'Acquisition failed', true)
        return
      }
      pendingOverrideOfferId = null
      pendingOverrideDecision = null
      inspectedOfferId = o.id
      const paid = r.data.priceSats ?? o.priceSats
      recentBuy = {
        offerId: o.id,
        title: o.title,
        shard: r.data.shard || `bought-${o.domain}`,
        seq: r.data.seq,
        dealId: r.data.dealId,
        paymentTxid: r.data.paymentTxid,
        priceSats: paid,
        sellerHandle: o.sellerHandle,
        sellerPub: r.data.sellerPub || o.sellerPub,
        spvVerified: r.data.spvVerified,
        nmuGrade: r.data.nmuGrade || o.grade,
        previewText: r.data.previewText,
        truthNote: r.data.truthNote
      }
      onToast(
        overridePolicy
          ? `Cedar override executed · Bought "${firstLine(o.title, 30)}"`
          : `Bought "${firstLine(o.title, 34)}" — added to Memories`
      )
      await onRefresh()
    } finally {
      acquireBusyId = null
    }
  }

  async function rateDeal(dealId: string, outcome: 'useful' | 'misleading') {
    if (!dealId || ratingBusyId) return
    ratingBusyId = dealId
    try {
      const r = await operatorJSON<{ ok?: boolean; error?: string }>(
        'POST',
        `/v1/market/deals/${encodeURIComponent(dealId)}/rate`,
        { outcome },
        `Rate deal as ${outcome}`
      )
      if (!r) return
      if (!r.ok || !r.data.ok) {
        onToast(r.data.error ?? 'Could not submit rating', true)
        return
      }
      ratedDeals = { ...ratedDeals, [dealId]: outcome }
      if (recentBuy?.dealId === dealId) {
        recentBuy = { ...recentBuy, ratedOutcome: outcome }
      }
      onToast(
        outcome === 'useful'
          ? 'Signed nektarrep2 rating emitted · Seller utility updated'
          : 'Signed nektarrep2 downgrade emitted · Seller utility updated'
      )
      await onRefresh()
    } finally {
      ratingBusyId = null
    }
  }

  async function muteSeller(sellerPub: string, sellerHandle: string) {
    if (!sellerPub) return
    const r = await operatorJSON<{ ok?: boolean; error?: string }>(
      'POST',
      '/v1/market/sellers/mute',
      { sellerPub },
      `Mute ${sellerHandle}`
    )
    if (!r) return
    if (!r.ok || !r.data.ok) {
      onToast(r.data.error ?? 'Could not mute seller', true)
      return
    }
    inspectedOfferId = null
    mobileInspectorOpen = false
    onToast(`Muted ${sellerHandle} locally`)
    await onRefresh()
  }

  async function unmuteSeller(sellerPub: string) {
    const r = await operatorJSON<{ ok?: boolean; error?: string }>(
      'DELETE',
      `/v1/market/sellers/mute/${encodeURIComponent(sellerPub)}`,
      undefined,
      'Unmute seller'
    )
    if (!r) return
    if (!r.ok || !r.data.ok) {
      onToast(r.data.error ?? 'Could not unmute seller', true)
      return
    }
    onToast(`Unmuted ${shortHash(sellerPub, 8, 4)}`)
    await onRefresh()
  }

  function openClaimDrawer(c: ClaimableMatch) {
    const id = c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`
    if (activeClaimId === id) {
      activeClaimId = null
      pendingOverrideClaimId = null
      return
    }
    activeWantId = null
    activeClaimId = id
    pendingOverrideClaimId = null
    claimDraft = c.scrubbedPreview || c.rawPreview
    claimVerdict = c.verdict
    claimRedactions = c.redactions
  }

  function openWantDrawer(wantId: string, maxSats: number) {
    if (activeWantId === wantId) {
      activeWantId = null
      pendingOverrideWantId = null
      return
    }
    activeClaimId = null
    activeWantId = wantId
    pendingOverrideWantId = null
    wantReplyPrice = String(Math.min(maxSats, 80))
  }

  async function recheckClaimScrub() {
    if (!claimDraft.trim()) return
    claimBusy = true
    try {
      const r = await operatorJSON<{ verdict: string; sanitizedText?: string; redactions?: number }>(
        'POST',
        '/v1/market/claim-preview',
        { text: claimDraft },
        'Privacy scrub check'
      )
      if (r && r.ok) {
        claimVerdict = r.data.verdict
        claimRedactions = r.data.redactions ?? 0
        if (r.data.verdict !== 'blocked' && r.data.sanitizedText) claimDraft = r.data.sanitizedText
      }
    } finally {
      claimBusy = false
    }
  }

  async function fillClaim(c: ClaimableMatch, overridePolicy = false) {
    if (claimBusy || claimVerdict === 'blocked' || !claimDraft.trim()) return
    const cid = c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`
    const price = Math.max(1, Math.floor(c.rewardSats || 50))
    const cedar = evalBidCedar(c.domain || c.matchShard || 'general', price)
    if (cedar.decision === 'DENY' && !overridePolicy) {
      pendingOverrideClaimId = cid
      return
    }
    if (!requireBrc100(`Fill buyer bid (+${fmtSats(price)}s)`)) return
    claimBusy = true
    try {
      const r = await operatorJSON(
        'POST',
        '/v1/tools/sellCapsule',
        {
          text: claimDraft.trim(),
          domains: [c.domain || c.matchShard || 'general'],
          priceSats: price,
          description: c.question.slice(0, 140),
          fillBid: true,
          overridePolicy,
          piiRedactions: claimRedactions
        },
        `Fill request for +${fmtSats(price)} sats`
      )
      if (!r || !r.ok) {
        if (r && r.status === 409) {
          brc100Prompt = {
            action: 'Fill buyer bid',
            reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign.'
          }
          return
        }
        if (r && r.status === 403) {
          pendingOverrideClaimId = cid
          return
        }
        if (r) onToast(r.data.error ?? 'Could not fill request', true)
        return
      }
      activeClaimId = null
      pendingOverrideClaimId = null
      onToast(
        overridePolicy
          ? `Cedar override executed · Filled (+${fmtSats(price)} sats)`
          : `Shared scrubbed answer (+${fmtSats(price)} sats)`
      )
      await onRefresh()
    } finally {
      claimBusy = false
    }
  }

  async function replyToWant(wantId: string, domain: string, maxSats: number, overridePolicy = false) {
    if (!wantReplyText.trim() || wantBusy) return
    const cedar = evalBidCedar(domain, maxSats)
    if (cedar.decision === 'DENY' && !overridePolicy) {
      pendingOverrideWantId = wantId
      return
    }
    if (!requireBrc100('Sign & send offer to buyer')) return
    wantBusy = true
    try {
      const priceSats = Math.max(1, parseInt(wantReplyPrice, 10) || Math.min(maxSats, 80))
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
        memory: domain || 'general',
        text: wantReplyText.trim(),
        domains: [domain || 'general'],
        priceSats,
        description: firstLine(wantReplyText.trim(), 120),
        fillBid: true,
        overridePolicy
      })
      if (!r.ok || r.data.ok === false) {
        if (r.status === 409) {
          brc100Prompt = {
            action: 'Send buyer offer',
            reason: r.data.error ?? 'Connect BRC-100 Desktop Wallet to sign.'
          }
          return
        }
        if (r.status === 403) {
          pendingOverrideWantId = wantId
          return
        }
        onToast(r.data.error ?? 'Offer failed', true)
        return
      }
      wantReplyText = ''
      activeWantId = null
      pendingOverrideWantId = null
      onToast(
        overridePolicy
          ? `Cedar override executed · Offered at ${fmtSats(priceSats)} sats`
          : `Offered answer at ${fmtSats(priceSats)} sats`
      )
      await onRefresh()
    } finally {
      wantBusy = false
    }
  }

  async function toggleStanding(orderId: string, paused: boolean) {
    const r = await operatorFetch(
      'POST',
      `/v1/market/standing/${encodeURIComponent(orderId)}/steer`,
      { paused },
      'Update standing bid'
    )
    if (r && r.ok) {
      onToast(paused ? 'Standing request paused' : 'Standing request active')
      await onRefresh()
    }
  }

  async function cancelStanding(orderId: string) {
    const r = await operatorFetch(
      'DELETE',
      `/v1/market/standing/${encodeURIComponent(orderId)}`,
      undefined,
      'Cancel standing bid'
    )
    if (r && r.ok) {
      onToast('Standing request cancelled')
      await onRefresh()
    }
  }

  async function invokeBox(b: BoxCatalogItem) {
    if (boxBusy) return
    boxErr = ''
    boxResult = null
    let parsed: unknown
    try {
      parsed = JSON.parse(boxInput)
    } catch {
      boxErr = 'Input must be valid JSON (0 sats charged).'
      return
    }
    if (!requireBrc100(`Execute ${b.name} (${fmtSats(b.callPriceSats)}s)`)) return
    boxBusy = true
    try {
      const r = await postJSON<{
        output?: string
        receiptToken?: string
        paidSats?: number
        error?: string
        reason?: string
      }>('/v1/boxes/invoke', { box: b.name, version: b.version, input: parsed })
      if (r.status === 409) {
        brc100Prompt = {
          action: `Execute ${b.name}`,
          reason: r.data.reason || r.data.error || 'Connect BRC-100 Desktop Wallet to authorize HTTP 402 payment.'
        }
        return
      }
      if (!r.ok) {
        boxErr = r.data.reason || r.data.error || `Rejected (${r.status})`
        return
      }
      boxResult = { output: r.data.output, token: r.data.receiptToken, paidSats: r.data.paidSats ?? b.callPriceSats }
      onToast(`Executed ${b.name} (-${fmtSats(r.data.paidSats ?? b.callPriceSats)} sats)`)
      await onRefresh()
    } finally {
      boxBusy = false
    }
  }
</script>

<div class="mkt-dash">
  <!-- Compact Top KPI Strip -->
  <header class="kpi-strip" aria-label="Market overview">
    <div class="kpi-group">
      <div class="kpi">
        <span class="kpi-lbl">BOOK SPREAD</span>
        <span class="kpi-val mono num">
          {#if orderBookView.bestBidPrice > 0 || orderBookView.bestAskPrice > 0}
            <span class="ok">{orderBookView.bestBidPrice > 0 ? `≤${fmtSats(orderBookView.bestBidPrice)}s` : '—'}</span>
            <span class="mut2">/</span>
            <span class="amber">{orderBookView.bestAskPrice > 0 ? `${fmtSats(orderBookView.bestAskPrice)}s` : '—'}</span>
            {#if orderBookView.spreadLabel !== '—'}
              <span class="xs" class:ok={orderBookView.spreadCrossed} class:mut={!orderBookView.spreadCrossed}>
                · {orderBookView.spreadLabel}
              </span>
            {/if}
          {:else if summary.shelfMaxAsk > 0}
            {fmtSats(summary.shelfMinAsk)}–{fmtSats(summary.shelfMaxAsk)} <small>sats</small>
            <span class="mut xs">· shelf med {fmtSats(summary.shelfMedianAsk)}s</span>
          {:else}
            <span class="mut">—</span>
          {/if}
        </span>
      </div>
      <div class="kpi">
        <span class="kpi-lbl">MY SHELF</span>
        <span class="kpi-val mono num">
          <strong class="ok">{summary.listedCount}</strong><span class="mut">/{summary.totalNotebooks}</span>
          <small>live</small>
        </span>
      </div>
      <div class="kpi">
        <span class="kpi-lbl">MATCHING BIDS</span>
        <span class="kpi-val mono num">
          <strong class="ok">{summary.matchingBidsCount}</strong> <small>fillable now</small>
        </span>
      </div>
      <div class="kpi">
        <span class="kpi-lbl">MY REAL NET</span>
        <span class="kpi-val mono num" class:ok={summary.netSats >= 0} class:amber={summary.netSats < 0}>
          {summary.netSats >= 0 ? '+' : ''}{fmtSats(summary.netSats)} <small>sats</small>
          <span class="mut xs">(+{fmtSats(summary.totalEarnedSats)} / -{fmtSats(summary.totalSpentSats)})</span>
        </span>
      </div>
      <div class="kpi">
        <span class="kpi-lbl">HUB BOOK</span>
        <span class="kpi-val mono num">
          {summary.activeOffers} <small>asks</small> · {summary.openRequests} <small>bids</small> · {summary.onlineHubs} <small>hubs</small>
        </span>
      </div>
    </div>

    <div class="kpi-acts">
      <button
        type="button"
        class="btn-ghost"
        aria-expanded={postReqOpen}
        onclick={() => {
          postReqOpen = !postReqOpen
          if (postReqOpen) addHubOpen = false
        }}
      >
        + Post bid
      </button>
      <button
        type="button"
        class="btn-pri"
        aria-expanded={addHubOpen}
        onclick={() => {
          addHubOpen = !addHubOpen
          if (addHubOpen) postReqOpen = false
        }}
      >
        + Add hub
      </button>
    </div>
  </header>

  {#if brc100Prompt && !brc100Gate.allowed && !(bookTab === 'offers' && selectedOffer)}
    <div class="brc-banner" role="status" aria-live="polite" data-testid="market-brc100-gate">
      <span class="brc-dot" aria-hidden="true"></span>
      <span class="bb-txt">
        <strong>BRC-100 signing required · {brc100Prompt.action}</strong>
        <span class="mut"> — {brc100Prompt.reason}</span>
      </span>
      <div class="bb-acts">
        <button type="button" class="btn-pri sm-btn" onclick={onOpenWalletSheet}>
          Connect BRC-100
        </button>
        <button
          type="button"
          class="link-btn"
          onclick={() => (brc100Prompt = null)}
          aria-label="Dismiss signing prompt"
        >
          ×
        </button>
      </div>
    </div>
  {/if}

  {#if recentBuy && !(bookTab === 'offers' && selectedOfferUnlocked)}
    <div class="audit-buy-card" role="status" aria-live="polite" data-testid="post-buy-audit-card">
      <div class="abc-top">
        <span class="bb-dot" aria-hidden="true"></span>
        <div class="abc-title">
          <strong>Bought “{firstLine(recentBuy.title, 48)}”</strong>
          <span class="xs mono mut">
            from {recentBuy.sellerHandle} (-{fmtSats(recentBuy.priceSats)} sats)
            {#if recentBuy.spvVerified} · <span class="ok">SPV ✓</span>{/if}
            {#if recentBuy.nmuGrade} · Grade {recentBuy.nmuGrade}{/if}
            {#if recentBuy.paymentTxid} · tx {shortSha(recentBuy.paymentTxid)}{/if}
          </span>
        </div>
        <button type="button" class="link-btn ml-auto" onclick={() => (recentBuy = null)} aria-label="Dismiss">×</button>
      </div>
      {#if recentBuy.previewText}
        <p class="abc-preview sm">{recentBuy.previewText}</p>
      {/if}
      <div class="abc-foot">
        <button
          type="button"
          class="btn-pri sm-btn"
          onclick={() => {
            const target = recentBuy
            if (target) onOpenMemory(target.shard, target.seq)
          }}
        >
          Open in Memories →
        </button>
        {#if recentBuy.dealId}
          <button
            type="button"
            class="row-act"
            class:pri={recentBuy.ratedOutcome === 'useful'}
            disabled={ratingBusyId === recentBuy.dealId}
            onclick={() => recentBuy?.dealId && void rateDeal(recentBuy.dealId, 'useful')}
          >
            {recentBuy.ratedOutcome === 'useful' ? 'Rated useful ✓' : 'Useful'}
          </button>
          <button
            type="button"
            class="row-act"
            class:warn-act={recentBuy.ratedOutcome === 'misleading'}
            disabled={ratingBusyId === recentBuy.dealId}
            onclick={() => recentBuy?.dealId && void rateDeal(recentBuy.dealId, 'misleading')}
          >
            {recentBuy.ratedOutcome === 'misleading' ? 'Flagged misleading' : 'Misleading'}
          </button>
        {/if}
        {#if recentBuy.sellerPub}
          <button
            type="button"
            class="link-btn xs mut"
            onclick={() => recentBuy?.sellerPub && void muteSeller(recentBuy.sellerPub, recentBuy.sellerHandle)}
          >
            Mute seller
          </button>
        {/if}
        {#if recentBuy.truthNote}
          <span class="xs mut2 ml-auto">{recentBuy.truthNote}</span>
        {/if}
      </div>
    </div>
  {/if}

  {#if addHubOpen}
    <form class="action-drawer" onsubmit={connectHub}>
      <label class="sr-only" for="dash-hub-url">Hub or overlay URL</label>
      <input
        id="dash-hub-url"
        type="text"
        class="in-txt"
        bind:value={newHubUrl}
        placeholder="Connect external hub or overlay URL (e.g. https://research-hub.example.org)"
        disabled={addHubBusy}
      />
      <button type="submit" class="btn-pri" disabled={addHubBusy || !newHubUrl.trim()}>
        {addHubBusy ? 'Connecting…' : 'Connect source'}
      </button>
      <button type="button" class="btn-ghost" onclick={() => (addHubOpen = false)}>Cancel</button>
    </form>
  {/if}

  {#if postReqOpen}
    <form class="action-drawer" onsubmit={postBuyerRequest}>
      <label class="sr-only" for="dash-req-q">Knowledge request question</label>
      <input
        id="dash-req-q"
        type="text"
        class="in-txt"
        bind:value={reqQuery}
        placeholder="Describe verified knowledge you want to buy from hubs…"
        disabled={reqBusy}
      />
      <label class="sr-only" for="dash-req-sats">Max bid in sats</label>
      <input id="dash-req-sats" type="number" min="1" class="in-num mono num" bind:value={reqMaxSats} />
      <span class="mut sm">max sats</span>
      <button type="submit" class="btn-pri" disabled={reqBusy || !reqQuery.trim()}>
        {reqBusy ? 'Posting…' : 'Post standing bid'}
      </button>
      <button type="button" class="btn-ghost" onclick={() => (postReqOpen = false)}>Cancel</button>
    </form>
  {/if}

  <!-- PRIMARY FOCAL ANCHOR: MARKET WORKSPACE (OFFERS MASTER-DETAIL | BUYER BIDS | REAL DEALS) -->
  <section class="orderbook-hero" aria-label="Live LightBSV Market">
    <!-- Single Compact Toolbar Row -->
    <div class="ob-toolbar">
      <div class="ob-tb-left">
        <div class="tf-seg" role="tablist" aria-label="Market view mode">
          <button
            type="button"
            role="tab"
            class:on={bookTab === 'offers'}
            aria-selected={bookTab === 'offers'}
            onclick={() => {
              bookTab = 'offers'
              mobileInspectorOpen = false
            }}
          >
            Offers · Encrypted ({orderBookView.externalOffersCount})
          </button>
          <button
            type="button"
            role="tab"
            class:on={bookTab === 'bids'}
            aria-selected={bookTab === 'bids'}
            onclick={() => (bookTab = 'bids')}
          >
            Buyer Bids ({orderBookView.visibleBids.length})
          </button>
          <button
            type="button"
            role="tab"
            class:on={bookTab === 'deals'}
            aria-selected={bookTab === 'deals'}
            onclick={() => (bookTab = 'deals')}
          >
            Real Deals ({myDeals.length})
          </button>
        </div>

        {#if mutedSellers.length > 0}
          <button
            type="button"
            class="row-act xs mono"
            aria-expanded={showMutedSellers}
            onclick={() => (showMutedSellers = !showMutedSellers)}
          >
            {mutedSellers.length} muted {showMutedSellers ? '▴' : '▾'}
          </button>
        {/if}
      </div>

      {#if bookTab !== 'deals'}
        <div class="ob-tb-right">
          <label class="sr-only" for="orderbook-search">Filter market</label>
          <input
            id="orderbook-search"
            type="search"
            class="ob-search"
            bind:value={bookSearch}
            placeholder={bookTab === 'offers' ? 'Filter offers or preview…' : 'Filter buyer bids…'}
            aria-label="Filter market"
          />

          <div class="tf-seg" role="group" aria-label="Cedar policy filter">
            <button
              type="button"
              class:on={policyFilterOn}
              aria-pressed={policyFilterOn}
              onclick={() => (policyFilterOn = true)}
            >
              Policy filtered
            </button>
            <button
              type="button"
              class:on={!policyFilterOn}
              aria-pressed={!policyFilterOn}
              onclick={() => (policyFilterOn = false)}
            >
              Show all{orderBookView.hiddenTotalCount > 0 ? ` (+${orderBookView.hiddenTotalCount})` : ''}
            </button>
          </div>

          {#if bookTab === 'offers' && orderBookView.myAsksCount > 0}
            <button
              type="button"
              class="row-act xs"
              class:accent={includeMyAsks}
              aria-pressed={includeMyAsks}
              onclick={() => (includeMyAsks = !includeMyAsks)}
              title="Include your own live My Shelf listings in the Offers list"
            >
              {includeMyAsks ? '✓ ' : ''}My asks ({orderBookView.myAsksCount})
            </button>
          {/if}

          <label class="sr-only" for="orderbook-sort">Sort market</label>
          <select
            id="orderbook-sort"
            class="ob-select"
            aria-label="Sort market"
            value={activePolicy.sortPreference}
            disabled={polBusy}
            onchange={(e) =>
              void savePolicyPrefs(undefined, (e.currentTarget as HTMLSelectElement).value as PolicySortPreference)
            }
          >
            <option value="policy_fit">Sort: Policy Fit</option>
            <option value="best_price">Sort: Best Price</option>
            <option value="domain_first">Sort: Domain</option>
          </select>

          <button
            type="button"
            class="tune-btn"
            class:on={policyDrawerOpen}
            aria-expanded={policyDrawerOpen}
            onclick={openPolicyDrawer}
          >
            Tune policy
          </button>
        </div>
      {:else if activeDeal}
        <div class="deals-readout mono num xs">
          <strong class:ok={activeDeal.deltaSats >= 0} class:amber={activeDeal.deltaSats < 0}>
            {activeDeal.deltaSats >= 0 ? '+' : ''}{fmtSats(activeDeal.deltaSats)}s
          </strong>
          <span>{prettyMemoryName(activeDeal.shard)}</span>
          <span class="mut">· {activeDeal.role === 'seller' ? 'Sold' : 'Bought'}</span>
          {#if activeDeal.txid}<span class="mut2">· TX {shortSha(activeDeal.txid)}</span>{/if}
        </div>
      {/if}
    </div>

    {#if showMutedSellers && mutedSellers.length > 0}
      <div class="muted-bar xs mono">
        <span class="mut">Muted sellers (hidden locally):</span>
        {#each mutedSellers as mp (mp)}
          <span class="muted-pill">
            <span>{shortHash(mp, 8, 4)}</span>
            <button type="button" class="link-btn amber xs" onclick={() => void unmuteSeller(mp)}>Unmute</button>
          </span>
        {/each}
      </div>
    {/if}

    <!-- On-Demand Cedar Policy Strip (hidden by default to keep Market in focus) -->
    {#if bookTab !== 'deals' && policyDrawerOpen}
      <div class="pol-drawer-wrap" data-testid="orderbook-policy-drawer">
        <div class="pol-meta xs mono">
          <span class="amber">CEDAR POLICY</span>
          <span>Cap ≤{fmtSats(activePolicy.maxPerDeal)}s</span>
          <span class="mut2">·</span>
          <span class="mut">
            Domains: {activePolicy.domains.length > 0 ? activePolicy.domains.join(', ') : 'any'}
          </span>
          <span class="mut2">·</span>
          <span class="ok">{summary.compliantOffersCount}/{summary.activeOffers} offers in policy</span>
          <button type="button" class="link-btn amber xs ml-auto" onclick={onOpenPolicySettings}>
            Full Cedar policy →
          </button>
        </div>
        <form class="pol-drawer" onsubmit={(e) => void savePolicyPrefs(e)}>
          <label class="pd-fld narrow">
            <span class="mut xs">Max / deal (sats)</span>
            <input
              type="number"
              min="1"
              class="in-sm mono num"
              bind:value={polMaxDeal}
              aria-label="Policy max sats per deal"
            />
          </label>
          <label class="pd-fld grow">
            <span class="mut xs">Preferred domains</span>
            <input
              type="text"
              class="in-sm"
              bind:value={polDomains}
              placeholder="postgres, sre, compliance"
              aria-label="Policy preferred domains"
            />
          </label>
          <button type="submit" class="btn-pri sm-btn" disabled={polBusy}>
            {polBusy ? 'Applying…' : 'Apply policy'}
          </button>
          <button type="button" class="link-btn xs" onclick={() => (policyDrawerOpen = false)}>Close</button>
        </form>
      </div>
    {/if}

    <!-- Market Body -->
    <div class="ob-body">
      {#if bookTab === 'offers'}
        <!-- MASTER-DETAIL SPLIT: ENCRYPTED OFFERS LIST (LEFT) + STICKY CAPSULE INSPECTOR (RIGHT) -->
        <div
          class="offers-split"
          class:mobile-detail={mobileInspectorOpen && Boolean(selectedOffer)}
          role="region"
          aria-label="Encrypted capsule offers and trust inspector"
          data-testid="offers-master-detail"
        >
          <!-- LEFT PANE: SCANNABLE ENCRYPTED OFFER LIST (starts directly below toolbar) -->
          <div class="offers-list-pane">
            <div class="offers-list">
              {#each orderBookView.visibleOffers as q (q.id)}
                {@const offer = offerById.get(q.id)}
                {@const isMine = q.side === 'my_ask'}
                {@const offerCedar = offer ? evalOfferCedar(offer) : null}
                {@const outOfPolicy = !isMine && (offerCedar?.decision === 'DENY' || !q.policyMatch)}
                {@const isSelected = Boolean(offer && selectedOffer?.id === offer.id)}
                {@const probeResult = offer ? probedByOfferId[offer.id] : undefined}
                {@const isProbed = Boolean(probeResult)}
                {@const isUnlocked = Boolean(offer && recentBuy?.offerId === offer.id)}
                {@const previewLine = offer?.previewSample || (offer?.summary && offer.summary !== q.title ? offer.summary : '')}
                {@const probedText = probeResult?.item?.text || ''}

                <button
                  type="button"
                  class="offer-card"
                  class:selected={isSelected}
                  class:mine={isMine}
                  class:out-policy={outOfPolicy}
                  data-testid={`offer-row-${q.id}`}
                  aria-current={isSelected ? 'true' : undefined}
                  onclick={() => {
                    if (isMine && q.shard) {
                      jumpToShelfTerms(q.shard)
                    } else if (offer) {
                      if (pendingOverrideOfferId && pendingOverrideOfferId !== offer.id) {
                        pendingOverrideOfferId = null
                        pendingOverrideDecision = null
                      }
                      inspectedOfferId = offer.id
                      mobileInspectorOpen = true
                    }
                  }}
                >
                  <div class="oc-top">
                    <span
                      class="oc-state"
                      class:unlocked={isUnlocked}
                      class:probed={!isUnlocked && isProbed}
                      class:mine-ico={isMine}
                      class:locked={!isMine && !isUnlocked && !isProbed}
                      aria-hidden="true"
                      title={isMine
                        ? 'Your live ask'
                        : isUnlocked
                          ? 'Unlocked in Memories'
                          : isProbed
                            ? 'Probed (1 SPV sample)'
                            : 'Encrypted capsule'}
                    >
                      {#if isMine}
                        <span class="mono xs">YOU</span>
                      {:else if isUnlocked}
                        <svg viewBox="0 0 16 16" width="13" height="13">
                          <rect x="3" y="7" width="10" height="7" rx="1.6" fill="none" stroke="currentColor" stroke-width="1.5" />
                          <path d="M5.5 7V5a2.5 2.5 0 0 1 4.7-1.2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
                        </svg>
                      {:else if isProbed}
                        <svg viewBox="0 0 16 16" width="13" height="13">
                          <circle cx="7" cy="7" r="4.3" fill="none" stroke="currentColor" stroke-width="1.5" />
                          <path d="M10.4 10.4L13.8 13.8" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
                        </svg>
                      {:else}
                        <svg viewBox="0 0 16 16" width="13" height="13">
                          <rect x="3" y="7" width="10" height="7" rx="1.6" fill="none" stroke="currentColor" stroke-width="1.5" />
                          <path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
                        </svg>
                      {/if}
                    </span>

                    <span class="oc-title">{q.title}</span>

                    <div class="oc-right mono num">
                      {#if !isMine}
                        {#if isUnlocked}
                          <span class="row-badge unlocked">UNLOCKED</span>
                        {:else if isProbed}
                          <span class="row-badge probed">PROBED</span>
                        {:else if outOfPolicy}
                          <span class="row-badge deny">CEDAR DENY</span>
                        {/if}
                        <span
                          class="oc-fit xs"
                          class:ok={!outOfPolicy && q.policyScore >= 75}
                          class:amber={!outOfPolicy && q.policyScore >= 45 && q.policyScore < 75}
                          class:mut={!outOfPolicy && q.policyScore < 45}
                          class:bad={outOfPolicy}
                        >
                          {q.policyScore}%
                        </span>
                      {/if}
                      <span
                        class="oc-price"
                        class:mine={isMine}
                        class:amber={!isMine && !outOfPolicy}
                        class:bad={outOfPolicy}
                      >
                        {fmtSats(q.priceSats)}s
                      </span>
                    </div>
                  </div>

                  <div
                    class="oc-preview xs"
                    class:mut-italic={!isMine && !isUnlocked && !probedText && !previewLine}
                    class:verified-line={Boolean((isUnlocked && recentBuy?.previewText) || probedText)}
                  >
                    {#if isMine}
                      Your live ask · {q.records ?? 0} recs · Click to edit terms in My Shelf
                    {:else if isUnlocked && recentBuy?.previewText}
                      <span class="oc-prefix ok">Verified sample:</span> {recentBuy.previewText}
                    {:else if probedText}
                      <span class="oc-prefix ok">Verified sample:</span> {probedText}
                    {:else if previewLine}
                      <span class="oc-prefix mut2">Teaser:</span> {previewLine}
                    {:else}
                      Metadata only · no seller teaser
                    {/if}
                  </div>

                  <div class="oc-meta mono num xs">
                    {#if isMine}
                      <span class="ok">My Shelf</span>
                      <span class="mut2">·</span>
                      <span class="mut">{q.domain}</span>
                    {:else}
                      {#if q.grade}
                        <strong class="amber">Grade {q.grade}</strong>
                        <span class="mut2">·</span>
                      {/if}
                      {#if q.reputation}
                        {#if q.reputation.trustTier === 'blocked'}
                          <span class="bad">Slashed</span>
                        {:else if q.reputation.directDeals > 0}
                          <span class="ok">
                            ● {Math.round(q.reputation.compositeBp / 100)}% ({q.reputation.directDeals})
                          </span>
                        {:else}
                          <span class="amber">◐ New · 50s cap</span>
                        {/if}
                        <span class="mut2">·</span>
                      {/if}
                      {#if !isProbed && q.hasQueryProbe && q.queryPriceSats}
                        <span class="ok">Probe {fmtSats(q.queryPriceSats)}s</span>
                        <span class="mut2">·</span>
                      {:else if q.hasBond}
                        <span class="ok">Bonded</span>
                        <span class="mut2">·</span>
                      {/if}
                      <span class="oc-counterparty mut">{q.counterparty}</span>
                      <span class="mut2">·</span>
                      <span class="mut">{q.domain}</span>
                      {#if outOfPolicy}
                        <span class="mut2">·</span>
                        <span class="bad">
                          {formatPolicyViolationLabel(q.violatedRules, activePolicy.maxPerDeal)}
                        </span>
                      {/if}
                    {/if}
                  </div>
                </button>
              {:else}
                <div class="empty-offers">
                  {#if policyFilterOn && orderBookView.hiddenOffersCount > 0}
                    <p class="sm mut m0">
                      {orderBookView.hiddenOffersCount} encrypted
                      {orderBookView.hiddenOffersCount === 1 ? 'offer is' : 'offers are'} outside your Cedar policy.
                    </p>
                    <button
                      type="button"
                      class="btn-ghost sm-btn"
                      onclick={() => (policyFilterOn = false)}
                    >
                      Show all offers (+{orderBookView.hiddenOffersCount}) →
                    </button>
                  {:else}
                    <p class="sm mut m0">No external encrypted offers on your connected hubs yet.</p>
                    <div class="empty-acts">
                      <button
                        type="button"
                        class="btn-pri sm-btn"
                        onclick={() => {
                          addHubOpen = true
                          postReqOpen = false
                        }}
                      >
                        + Add hub
                      </button>
                      <button
                        type="button"
                        class="btn-ghost sm-btn"
                        onclick={() => {
                          postReqOpen = true
                          addHubOpen = false
                        }}
                      >
                        + Post bid
                      </button>
                      {#if orderBookView.myAsksCount > 0 && !includeMyAsks}
                        <button
                          type="button"
                          class="link-btn amber xs"
                          onclick={() => (includeMyAsks = true)}
                        >
                          Show my {orderBookView.myAsksCount} shelf asks
                        </button>
                      {/if}
                    </div>
                  {/if}
                </div>
              {/each}
            </div>
          </div>

          <!-- RIGHT PANE: STICKY ENCRYPTED CAPSULE INSPECTOR -->
          <div class="offers-inspector-pane">
            {#if selectedOffer}
              <MarketOfferTrustDrawer
                offer={selectedOffer}
                needsOverride={selectedOfferNeedsOverride}
                outOfPolicy={selectedOfferOutOfPolicy}
                activeDecision={selectedOfferNeedsOverride && pendingOverrideDecision
                  ? pendingOverrideDecision
                  : selectedOfferCedar ?? evalOfferCedar(selectedOffer)}
                {acquireBusyId}
                brc100Allowed={brc100Gate.allowed}
                brc100Code={brc100Gate.code}
                brc100Reason={brc100Gate.reason}
                zkStatus={s.zk ?? null}
                cachedProbe={probedByOfferId[selectedOffer.id] ?? null}
                unlockedBuy={selectedOfferUnlocked}
                {ratingBusyId}
                onBuy={(o, ov) => void buyOffer(o, ov)}
                onCancelOverride={() => {
                  pendingOverrideOfferId = null
                  pendingOverrideDecision = null
                }}
                {onOpenPolicySettings}
                {onOpenWalletSheet}
                onMuteSeller={(pub, handle) => void muteSeller(pub, handle)}
                onProbed={(id, res) => {
                  probedByOfferId = { ...probedByOfferId, [id]: res }
                }}
                onRateDeal={(id, outcome) => void rateDeal(id, outcome)}
                {onOpenMemory}
                onBackMobile={() => (mobileInspectorOpen = false)}
                {onToast}
              />
            {:else}
              <div class="inspector-empty">
                <div class="ie-ico" aria-hidden="true">
                  <svg viewBox="0 0 24 24" width="22" height="22">
                    <rect x="5" y="11" width="14" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.6" />
                    <path d="M8 11V8a4 4 0 0 1 8 0v3" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" />
                  </svg>
                </div>
                <strong>Encrypted Capsule Inspector</strong>
                <p class="xs mut m0">
                  External offers stay encrypted until purchased. Select any offer to inspect its NMU-1 grade,
                  PII-scrubbed teaser, seller 6D track record, collateral bond, and optional HTTP 402 micro-probe.
                </p>
              </div>
            {/if}
          </div>
        </div>
      {:else if bookTab === 'bids'}
        <!-- FULL-WIDTH BUYER BIDS (Claimable Matches + Open Wants) -->
        <div class="bids-full" role="region" aria-label="Open Buyer Bids" data-testid="buyer-bids-pane">
          <div class="vb-head mono xs">
            <span class="ok">BIDS · BUYERS ({orderBookView.visibleBids.length})</span>
            <span class="mut2">FIT · MAX BID · ACTION</span>
          </div>

          <div class="vb-list">
            {#each orderBookView.visibleBids as q (q.id)}
              {@const claim = claimById.get(q.id)}
              {@const want = wantById.get(q.id)}
              {@const pct = computeDepthWidthPct(q.priceSats, orderBookView.maxBookPrice)}
              {@const claimOpen = Boolean(claim && activeClaimId === q.id)}
              {@const wantOpen = Boolean(want && activeWantId === q.id)}
              {@const claimNeedsOverride = Boolean(claim && pendingOverrideClaimId === q.id)}
              {@const wantNeedsOverride = Boolean(want && pendingOverrideWantId === q.id)}
              {@const bidCedar = evalBidCedar(q.domain || 'general', q.priceSats)}
              {@const bidDenied = bidCedar.decision === 'DENY' || !q.policyMatch}
              {@const rowExpanded = claimOpen || wantOpen || claimNeedsOverride || wantNeedsOverride}

              <div class="ob-entry" class:expanded={rowExpanded} class:out-policy={bidDenied}>
                <div class="ob-row bid">
                  <span
                    class="ob-depth"
                    class:bid={!bidDenied}
                    class:over-bid={bidDenied}
                    style={`width: ${pct}%`}
                    aria-hidden="true"
                  ></span>

                  <div class="ob-main">
                    <button
                      type="button"
                      class="ob-title-btn"
                      onclick={() => {
                        if (claim) openClaimDrawer(claim)
                        else if (want) openWantDrawer(want.wantId, want.maxSats)
                      }}
                    >
                      {q.title}
                    </button>
                    <div class="ob-meta xs">
                      {#if claim}
                        <span class="ok">Matches {prettyMemoryName(claim.matchShard)}</span>
                      {:else if q.fillableNow}
                        <span class="ok">Fillable now</span>
                      {:else}
                        <span class="mut">{q.hubName}</span>
                      {/if}
                      <span class="mut2">·</span>
                      <span class="mut mono">{q.domain}</span>
                      {#if bidDenied}
                        <span class="mut2">·</span>
                        <span class="bad">
                          {formatPolicyViolationLabel(q.violatedRules, activePolicy.maxPerDeal)}
                        </span>
                      {:else if q.matchesPolicyDomain}
                        <span class="mut2">·</span>
                        <span class="mut">Policy domain</span>
                      {/if}
                    </div>
                  </div>

                  <span
                    class="ob-fit mono xs num"
                    class:ok={!bidDenied && q.policyScore >= 75}
                    class:mut={!bidDenied && q.policyScore < 75}
                    class:bad={bidDenied}
                  >
                    {q.policyScore}%
                  </span>

                  <span class="ob-price mono num" class:ok={!bidDenied} class:bad={bidDenied}>
                    ≤{fmtSats(q.priceSats)}s
                  </span>

                  <div class="ob-acts">
                    {#if claim}
                      <button
                        type="button"
                        class="row-act"
                        class:accent={!bidDenied}
                        class:warn-act={bidDenied}
                        aria-expanded={claimOpen}
                        onclick={() => openClaimDrawer(claim)}
                      >
                        {claimOpen ? 'Close' : 'Fill'}
                      </button>
                    {:else if want}
                      <button
                        type="button"
                        class="row-act"
                        class:warn-act={bidDenied}
                        aria-expanded={wantOpen}
                        onclick={() => openWantDrawer(want.wantId, want.maxSats)}
                      >
                        {wantOpen ? 'Close' : bidDenied ? 'Inspect' : 'Offer'}
                      </button>
                    {/if}
                  </div>
                </div>

                <!-- Inline Claimable Match Fulfillment Drawer -->
                {#if claim && (claimOpen || claimNeedsOverride)}
                  <div class="ob-drawer" data-testid={`bid-drawer-${q.id}`}>
                    <div class="xs mut">
                      Scrubbed preview buyer receives ({claimRedactions > 0
                        ? `${claimRedactions} private items redacted`
                        : 'Clean'}):
                    </div>
                    <textarea
                      class="in-ta"
                      rows="2"
                      bind:value={claimDraft}
                      onblur={() => void recheckClaimScrub()}
                      aria-label="Scrubbed answer preview"
                    ></textarea>
                    {#if claimNeedsOverride}
                      <div class="cedar-gate" role="alert">
                        <div class="cg-head xs mono">
                          <strong class="bad">CEDAR DENY</strong>
                          {#if bidCedar.violatedRules.length > 0}
                            <span class="mut">· {bidCedar.violatedRules.join(', ')}</span>
                          {/if}
                        </div>
                        <ul class="cg-reasons xs">
                          {#each bidCedar.reasons as reason}
                            <li>{reason}</li>
                          {/each}
                        </ul>
                        <div class="it-foot">
                          <button
                            type="button"
                            class="btn-danger sm-btn"
                            disabled={claimBusy}
                            onclick={() => void fillClaim(claim, true)}
                          >
                            {claimBusy ? 'Sharing…' : `Confirm 1-time override (+${fmtSats(claim.rewardSats)}s)`}
                          </button>
                          <button type="button" class="link-btn amber xs" onclick={onOpenPolicySettings}>
                            Edit Cedar policy →
                          </button>
                          <button
                            type="button"
                            class="link-btn xs ml-auto"
                            onclick={() => (pendingOverrideClaimId = null)}
                          >
                            Cancel
                          </button>
                        </div>
                      </div>
                    {:else}
                      <div class="it-foot">
                        <button
                          type="button"
                          class="btn-pri sm-btn"
                          disabled={claimBusy || claimVerdict === 'blocked'}
                          onclick={() => void fillClaim(claim, false)}
                        >
                          {claimBusy ? 'Sharing…' : `Scrub & share (+${fmtSats(claim.rewardSats)} sats)`}
                        </button>
                        <button
                          type="button"
                          class="link-btn"
                          onclick={() => onOpenMemory(claim.matchShard, claim.matchSeq)}
                        >
                          Inspect memory →
                        </button>
                      </div>
                    {/if}
                  </div>
                {/if}

                <!-- Inline Open Buyer Want Offer Drawer -->
                {#if want && (wantOpen || wantNeedsOverride)}
                  <div class="ob-drawer" data-testid={`bid-drawer-${q.id}`}>
                    <textarea
                      class="in-ta"
                      rows="2"
                      bind:value={wantReplyText}
                      placeholder="Write verified knowledge to sell to this buyer…"
                      aria-label="Knowledge offer text"
                    ></textarea>
                    <div class="it-foot">
                      <input
                        type="number"
                        min="1"
                        class="in-sm mono num w-sats"
                        bind:value={wantReplyPrice}
                        aria-label="Offer price in sats"
                      />
                      <span class="xs mut">sats</span>
                      <button
                        type="button"
                        class="btn-pri sm-btn"
                        disabled={wantBusy || !wantReplyText.trim()}
                        onclick={() => void replyToWant(want.wantId, want.domain, want.maxSats, false)}
                      >
                        {wantBusy ? 'Sending…' : 'Scrub & offer'}
                      </button>
                    </div>
                    {#if wantNeedsOverride}
                      <div class="cedar-gate" role="alert">
                        <div class="cg-head xs mono">
                          <strong class="bad">CEDAR DENY</strong>
                          <span class="mut2">· {bidCedar.violatedRules.join(', ')}</span>
                        </div>
                        <ul class="cg-reasons xs">
                          {#each bidCedar.reasons as reason}
                            <li>{reason}</li>
                          {/each}
                        </ul>
                        <div class="it-foot">
                          <button
                            type="button"
                            class="btn-danger sm-btn"
                            disabled={wantBusy}
                            onclick={() => void replyToWant(want.wantId, want.domain, want.maxSats, true)}
                          >
                            Confirm 1-time override
                          </button>
                          <button type="button" class="link-btn amber xs" onclick={onOpenPolicySettings}>
                            Edit Cedar policy →
                          </button>
                        </div>
                      </div>
                    {/if}
                  </div>
                {/if}
              </div>
            {:else}
              <div class="empty-sm">
                {policyFilterOn && orderBookView.hiddenBidsCount > 0
                  ? `${orderBookView.hiddenBidsCount} buyer ${orderBookView.hiddenBidsCount === 1 ? 'bid' : 'bids'} outside your Cedar policy.`
                  : 'No buyer bids match this filter.'}
                {#if policyFilterOn && orderBookView.hiddenBidsCount > 0}
                  <button
                    type="button"
                    class="link-btn amber xs ml-inline"
                    onclick={() => (policyFilterOn = false)}
                  >
                    Show all →
                  </button>
                {/if}
              </div>
            {/each}
          </div>
        </div>
      {:else}
        <!-- Real Local Settled Deals Timeline Chart -->
        <div class="deals-chart-wrap">
          {#if dealsGeom.bars.length > 0}
            <svg
              viewBox={`0 0 ${W} ${H}`}
              class="book-svg"
              role="img"
              aria-label="Your node's real settled deals in satoshis"
              onpointerleave={() => (hoveredDealId = null)}
            >
              <line x1={D_PAD_L} y1={D_PAD_T} x2={W - D_PAD_R} y2={D_PAD_T} class="grid-line" />
              <line x1={D_PAD_L} y1={dealsGeom.midY} x2={W - D_PAD_R} y2={dealsGeom.midY} class="zero-line" />
              <line x1={D_PAD_L} y1={H - D_PAD_B} x2={W - D_PAD_R} y2={H - D_PAD_B} class="grid-line" />

              <text x={W - 8} y={D_PAD_T + 4} text-anchor="end" class="axis-lbl mono ok">+{dealsGeom.niceAbs}s</text>
              <text x={W - 8} y={dealsGeom.midY + 3.5} text-anchor="end" class="axis-lbl mono">0s</text>
              <text x={W - 8} y={H - D_PAD_B + 4} text-anchor="end" class="axis-lbl mono amber">
                -{dealsGeom.niceAbs}s
              </text>

              {#each dealsGeom.bars as b (b.d.id)}
                {@const isHot = activeDeal?.id === b.d.id}
                {@const isEarned = b.d.deltaSats >= 0}
                <!-- svelte-ignore a11y_click_events_have_key_events -->
                <!-- svelte-ignore a11y_no_static_element_interactions -->
                <g
                  class="q-row"
                  onpointerenter={() => (hoveredDealId = b.d.id)}
                  onclick={() => {
                    if (b.d.shard) onOpenMemory(b.d.shard)
                  }}
                >
                  <rect
                    x={b.x}
                    y={b.y}
                    width={b.w}
                    height={b.h}
                    rx="4"
                    class="deal-bar"
                    class:earned={isEarned}
                    class:spent={!isEarned}
                    class:hot={isHot}
                  />
                  <text
                    x={b.cx}
                    y={isEarned ? b.y - 5 : b.y + b.h + 12}
                    text-anchor="middle"
                    class="axis-lbl mono"
                    class:ok={isEarned}
                    class:amber={!isEarned}
                  >
                    {isEarned ? '+' : ''}{b.d.deltaSats}s
                  </text>
                  <text x={b.cx} y={H - 7} text-anchor="middle" class="axis-lbl mono">
                    {firstLine(prettyMemoryName(b.d.shard), 24)}
                  </text>
                </g>
              {/each}
            </svg>
          {:else}
            <div class="empty-sm">
              No settled deals yet. Buy an offer or fill a buyer bid in the Order Book to record your first settlement.
            </div>
          {/if}
          {#if myDeals.length > 0}
            <div class="deals-rate-list">
              {#each [...myDeals].reverse().slice(0, 12) as d (d.id)}
                {@const rated = ratedDeals[d.id]}
                <div class="dr-row">
                  <span class="side-tag mono" class:ok={d.role === 'seller'} class:amber={d.role !== 'seller'}>
                    {d.role === 'seller' ? 'SOLD' : 'BOUGHT'}
                  </span>
                  <div class="di-main">
                    <div class="di-title">{prettyMemoryName(d.shard || d.id)}</div>
                    <div class="di-sub xs mut">
                      <span>{d.cause}</span>
                      {#if d.deliveredPreview}<span>· “{d.deliveredPreview}”</span>{/if}
                    </div>
                  </div>
                  <div class="di-acts">
                    {#if d.canRate}
                      <button
                        type="button"
                        class="row-act"
                        class:pri={rated === 'useful'}
                        disabled={ratingBusyId === d.id}
                        onclick={() => void rateDeal(d.id, 'useful')}
                      >
                        {rated === 'useful' ? 'Useful ✓' : 'Useful'}
                      </button>
                      <button
                        type="button"
                        class="row-act"
                        class:warn-act={rated === 'misleading'}
                        disabled={ratingBusyId === d.id}
                        onclick={() => void rateDeal(d.id, 'misleading')}
                      >
                        {rated === 'misleading' ? 'Flagged' : 'Misleading'}
                      </button>
                    {/if}
                    {#if d.role === 'buyer' && d.counterpartyPub}
                      <button
                        type="button"
                        class="link-btn xs mut"
                        onclick={() => void muteSeller(d.counterpartyPub!, shortHash(d.counterpartyPub!, 8, 4))}
                      >
                        Mute
                      </button>
                    {/if}
                    {#if d.shard}
                      <button type="button" class="row-act" onclick={() => onOpenMemory(d.shard)}>Open</button>
                    {/if}
                  </div>
                </div>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </div>
  </section>

  <!-- LOWER WORKSPACE DOCK (My Shelf · Standing Bids · Tools) -->
  <section class="lower-deck" aria-label="Market workspace dock">
    <div id="market-workspace-dock" class="board-pane" data-testid="market-workspace-dock">
      <div class="bp-head">
        <div class="dock-tabs" role="tablist" aria-label="Market workspace sections">
          <button
            type="button"
            role="tab"
            aria-selected={dockTab === 'shelf'}
            class:on={dockTab === 'shelf'}
            onclick={() => (dockTab = 'shelf')}
          >
            My Shelf ({notebooks.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={dockTab === 'standing'}
            class:on={dockTab === 'standing'}
            onclick={() => (dockTab = 'standing')}
          >
            Standing Bids ({standingOrders.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={dockTab === 'tools'}
            class:on={dockTab === 'tools'}
            onclick={() => (dockTab = 'tools')}
          >
            Tools ({scopedBoxes.length})
          </button>
        </div>

        {#if dockTab === 'shelf'}
          <div class="tf-seg" role="group" aria-label="Filter My Shelf">
            <button type="button" class:on={shelfFilter === 'all'} onclick={() => (shelfFilter = 'all')}>
              All
            </button>
            <button type="button" class:on={shelfFilter === 'live'} onclick={() => (shelfFilter = 'live')}>
              On Sale ({summary.listedCount})
            </button>
            <button type="button" class:on={shelfFilter === 'local'} onclick={() => (shelfFilter = 'local')}>
              Local
            </button>
          </div>
        {:else if dockTab === 'standing'}
          <button
            type="button"
            class="row-act"
            onclick={() => {
              postReqOpen = true
              addHubOpen = false
            }}
          >
            + Post bid
          </button>
        {/if}
      </div>

      <!-- TAB 1: MY SHELF -->
      {#if dockTab === 'shelf'}
        <div class="table-head mono xs mut">
          <span>Memory</span>
          <span class="r">Price</span>
          <span>Conditions</span>
          <span>Status</span>
          <span class="r">Action</span>
        </div>

        <div class="shelf-table">
          {#each shelfRows as row (row.nb.id)}
            {@const listing = row.listing}
            {@const live = Boolean(listing?.active)}
            {@const isEditing = editingShard === row.nb.id}
            {@const busy = shelfBusyShard === row.nb.id}
            <div class="st-group" class:editing={isEditing}>
              <div class="st-row">
                <div class="st-mem">
                  <button type="button" class="mem-link" onclick={() => onOpenMemory(row.nb.id)}>
                    {row.nb.name}
                  </button>
                  <span class="mut xs mono num">
                    {row.frags.length} {row.frags.length === 1 ? 'rec' : 'recs'}
                    {#if listing && listing.works > 0}
                      · {listing.works} sales · <span class="ok">{fmtSats(listing.earned)}s</span>
                    {:else if !row.anchored}
                      · <span class="amber">Draft</span>
                    {/if}
                  </span>
                </div>

                <div class="st-price mono num r">
                  {#if listing}
                    <strong>{fmtSats(listing.priceSats ?? 0)}</strong><span class="mut">s</span>
                  {:else}
                    <span class="mut2">—</span>
                  {/if}
                </div>

                <div class="st-cond xs">
                  {#if listing}
                    <span>{formatRightsLabel(listing.usageRights)}</span>
                    <span class="mut">· {formatFreshnessLabel(listing.freshnessClass)}</span>
                  {:else}
                    <span class="mut2">Local only</span>
                  {/if}
                </div>

                <div class="st-status">
                  <button
                    type="button"
                    role="switch"
                    aria-checked={live}
                    aria-label={`Toggle ${row.nb.name} market listing`}
                    class="mini-switch"
                    class:on={live}
                    disabled={busy || anchoring}
                    onclick={() => void toggleShelfLive(row.nb.id, row.anchored, listing)}
                  >
                    <span class="msw-dot"></span>
                    <span>{live ? 'Live' : listing ? 'Paused' : 'Off'}</span>
                  </button>
                </div>

                <div class="st-act r">
                  <button type="button" class="row-act" onclick={() => openShelfEdit(row.nb.id)}>
                    {isEditing ? 'Close' : listing ? 'Terms' : 'List'}
                  </button>
                </div>
              </div>

              {#if isEditing}
                <form class="inline-terms" onsubmit={(e) => void saveShelfTerms(e, row.nb.id, row.anchored)}>
                  <div class="it-grid">
                    <label class="it-fld narrow">
                      <span class="mut xs">Spot price (sats)</span>
                      <input type="number" min="1" class="in-sm mono num" bind:value={editPrice} />
                    </label>
                    <label class="it-fld narrow">
                      <span class="mut xs">Probe 1 query (sats, 0=off)</span>
                      <input type="number" min="0" class="in-sm mono num" bind:value={editQueryPrice} />
                    </label>
                    <label class="it-fld">
                      <span class="mut xs">Usage rights</span>
                      <select class="in-sm" bind:value={editRights}>
                        <option value="inference_only">Inference only</option>
                        <option value="distill_resellable">Distill &amp; resell</option>
                      </select>
                    </label>
                    <label class="it-fld">
                      <span class="mut xs">Freshness</span>
                      <select class="in-sm" bind:value={editFreshness}>
                        <option value="ephemeral">Ephemeral (live)</option>
                        <option value="versioned">Versioned</option>
                        <option value="evergreen">Evergreen (static)</option>
                      </select>
                    </label>
                    <label class="it-fld">
                      <span class="mut xs">Topics</span>
                      <input type="text" class="in-sm" bind:value={editDomains} placeholder="postgres, sre" />
                    </label>
                  </div>
                  <div class="it-preview-box">
                    <div class="it-prev-hd">
                      <span class="mut xs">Public description &amp; safe preview (opt-in · fail-closed secret/PII scrubbed)</span>
                      <button
                        type="button"
                        class="link-btn amber xs"
                        disabled={suggestBusy}
                        onclick={() => void suggestSafePreview(row.nb.id)}
                      >
                        {suggestBusy ? 'Drafting…' : 'Suggest safe preview'}
                      </button>
                    </div>
                    <input
                      type="text"
                      maxlength="280"
                      class="in-sm"
                      bind:value={editDescription}
                      placeholder="Short buyer-facing summary (e.g. Postgres 16 WAL tuning & failover runbook)"
                      aria-label="Public listing description"
                    />
                    <textarea
                      rows="2"
                      maxlength="280"
                      class="in-ta"
                      bind:value={editPreviewSample}
                      placeholder="Optional safe outline or redacted sample (max 280 chars — reviewed by you before publish)"
                      aria-label="Safe public preview sample"
                    ></textarea>
                    {#if previewReviewNote}
                      <div class="xs amber">{previewReviewNote}</div>
                    {/if}
                  </div>
                  <div class="it-foot">
                    <button type="submit" class="btn-pri sm-btn" disabled={busy}>
                      {busy
                        ? 'Saving…'
                        : listing
                          ? 'Save & keep live'
                          : row.anchored
                            ? 'Publish on Market'
                            : 'Seal & publish'}
                    </button>
                    <button type="button" class="link-btn" onclick={() => onOpenMemory(row.nb.id)}>
                      Open Git tree →
                    </button>
                    {#if listing}
                      <button
                        type="button"
                        class="link-btn bad ml-auto"
                        disabled={busy}
                        onclick={() => void removeShelfListing(row.nb.id)}
                      >
                        Unlist
                      </button>
                    {/if}
                  </div>
                </form>
              {/if}
            </div>
          {:else}
            <div class="empty-sm">No local memories match this filter.</div>
          {/each}
        </div>

      <!-- TAB 2: YOUR STANDING BIDS -->
      {:else if dockTab === 'standing'}
        <div class="dock-list">
          {#each standingOrders as so (so.orderId)}
            {@const paused = so.status.toLowerCase() === 'paused'}
            <div class="dock-item">
              <div class="di-row">
                <span class="side-tag mut mono">MY BID</span>
                <div class="di-main">
                  <div class="di-title">{so.query || (so.domains ?? []).join(', ')}</div>
                  <div class="di-sub xs mut">
                    <span>{paused ? 'Paused' : 'Listening across hubs'}</span>
                    {#if (so.domains ?? []).length > 0}<span>· {(so.domains ?? []).join(', ')}</span>{/if}
                  </div>
                </div>
                <span class="di-price mono num">≤{fmtSats(so.maxSats)}s</span>
                <div class="di-acts">
                  <button type="button" class="row-act" onclick={() => void toggleStanding(so.orderId, !paused)}>
                    {paused ? 'Resume' : 'Pause'}
                  </button>
                  <button
                    type="button"
                    class="link-btn bad xs"
                    aria-label="Cancel standing bid"
                    onclick={() => void cancelStanding(so.orderId)}
                  >
                    ×
                  </button>
                </div>
              </div>
            </div>
          {:else}
            <div class="empty-sm">No active standing bids. Click + Post bid to listen across hubs.</div>
          {/each}
        </div>

      <!-- TAB 3: PAY-PER-CALL WASM TOOLS -->
      {:else}
        <div class="dock-list">
          {#each scopedBoxes as b (b.name + b.version)}
            {@const open = activeBoxName === b.name}
            <div class="dock-item" class:open>
              <div class="di-row">
                <span class="side-tag tool mono">TOOL</span>
                <div class="di-main">
                  <div class="di-title">{b.name} <span class="mut mono xs">v{b.version}</span></div>
                  <div class="di-sub xs mut">
                    <span>{b.executionMode}</span>
                    {#if b.domains?.length}<span>· {b.domains.join(', ')}</span>{/if}
                  </div>
                </div>
                <span class="di-price mono num">{fmtSats(b.callPriceSats)}s</span>
                <button
                  type="button"
                  class="row-act"
                  aria-expanded={open}
                  onclick={() => {
                    activeBoxName = open ? null : b.name
                    boxErr = ''
                    boxResult = null
                  }}
                >
                  {open ? 'Close' : 'Run'}
                </button>
              </div>
              {#if open}
                <div class="ob-drawer">
                  <textarea
                    class="in-ta mono"
                    rows="2"
                    bind:value={boxInput}
                    placeholder="JSON input"
                    aria-label={`JSON input for ${b.name}`}
                  ></textarea>
                  {#if boxErr}<div class="bad xs">{boxErr}</div>{/if}
                  <div class="it-foot">
                    <button type="button" class="btn-pri sm-btn" disabled={boxBusy} onclick={() => void invokeBox(b)}>
                      {boxBusy ? 'Running…' : `Execute (${fmtSats(b.callPriceSats)} sats)`}
                    </button>
                    <span class="xs mut">Invalid input rejected at 0 sats</span>
                  </div>
                  {#if boxResult?.output}
                    <pre class="box-pre mono">{boxResult.output}</pre>
                  {/if}
                </div>
              {/if}
            </div>
          {:else}
            <div class="empty-sm">No WASM tools available on this hub filter.</div>
          {/each}
        </div>
      {/if}
    </div>
  </section>
</div>

<style>
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip: rect(0 0 0 0);
    white-space: nowrap;
  }

  .mkt-dash {
    display: flex;
    flex-direction: column;
    gap: 0.72rem;
    padding-bottom: 2rem;
  }

  /* Top KPI Strip (includes live Book Spread pulse to flatten top chrome) */
  .kpi-strip {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.85rem;
    flex-wrap: wrap;
    padding: 0.54rem 0.9rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
  }
  .kpi-group {
    display: flex;
    align-items: center;
    gap: 1.4rem;
    flex-wrap: wrap;
  }
  .kpi {
    display: flex;
    flex-direction: column;
    gap: 0.12rem;
  }
  .kpi-lbl {
    font-size: 10.5px;
    font-weight: 600;
    letter-spacing: 0.06em;
    color: var(--mut2);
  }
  .kpi-val {
    font-size: 14px;
    font-weight: 600;
    color: var(--ink);
    display: inline-flex;
    align-items: baseline;
    gap: 0.25rem;
  }
  .kpi-val small {
    font-size: 11.5px;
    font-weight: 400;
    color: var(--mut);
  }
  .kpi-acts {
    display: flex;
    align-items: center;
    gap: 0.45rem;
  }

  .action-drawer {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
    padding: 0.65rem 0.85rem;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: var(--radius);
  }
  .in-txt {
    flex: 1;
    min-width: 220px;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.7rem;
    font-size: var(--text-sm);
  }
  .in-num {
    width: 82px;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.55rem;
    font-size: var(--text-sm);
    text-align: right;
  }

  /* Primary Full-Width Order Book Hero */
  .orderbook-hero,
  .board-pane {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    min-width: 0;
  }

  .ob-toolbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding: 0.65rem 0.95rem;
    border-bottom: 1px solid var(--line);
  }
  .ob-tb-left,
  .ob-tb-right {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .ob-search {
    width: 178px;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.28rem 0.58rem;
    font-size: 12px;
  }
  .ob-select {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink2);
    padding: 0.28rem 0.52rem;
    font-size: 12px;
    cursor: pointer;
  }
  .tune-btn {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--amber);
    padding: 0.28rem 0.62rem;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .tune-btn:hover,
  .tune-btn.on {
    border-color: var(--amber);
    background: var(--amber-soft);
  }

  .tf-seg {
    display: inline-flex;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 2px;
    gap: 2px;
  }
  .tf-seg button {
    background: transparent;
    border: 0;
    border-radius: 5px;
    color: var(--mut);
    padding: 0.2rem 0.52rem;
    font-size: 11.5px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .tf-seg button.on {
    background: var(--surf2);
    color: var(--ink);
  }

  /* On-Demand Cedar Policy Drawer */
  .pol-drawer-wrap {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.65rem 0.95rem;
    background: var(--bg-deep);
    border-bottom: 1px solid var(--line);
  }
  .pol-meta {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .pol-drawer {
    display: flex;
    align-items: flex-end;
    gap: 0.6rem;
    flex-wrap: wrap;
  }
  .pd-fld {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .pd-fld.narrow {
    width: 128px;
  }
  .pd-fld.grow {
    flex: 1;
    min-width: 220px;
  }

  .deals-readout {
    display: flex;
    align-items: baseline;
    gap: 0.45rem;
    flex-wrap: wrap;
  }

  /* Market Body & Master-Detail Encrypted Offers Split */
  .ob-body {
    background: var(--bg-deep);
    border-radius: 0 0 var(--radius) var(--radius);
    display: flex;
    flex-direction: column;
  }

  /* Master-Detail Encrypted Offers Split */
  .offers-split {
    width: 100%;
    display: grid;
    grid-template-columns: minmax(0, 1.32fr) minmax(350px, 1fr);
    min-height: 360px;
    align-items: stretch;
  }
  .offers-list-pane {
    display: flex;
    flex-direction: column;
    min-width: 0;
    border-right: 1px solid var(--line);
  }
  .offers-inspector-pane {
    display: flex;
    flex-direction: column;
    min-width: 0;
    background: var(--surf);
    border-radius: 0 0 var(--radius) 0;
    overflow: hidden;
  }
  .offers-list {
    display: flex;
    flex-direction: column;
    padding: 0.45rem 0.55rem 0.6rem;
    gap: 0.38rem;
  }
  .offer-card {
    width: 100%;
    text-align: left;
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    padding: 0.65rem 0.78rem;
    border-radius: 8px;
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--ink);
    cursor: pointer;
    transition: border-color 130ms var(--ease), background-color 130ms var(--ease);
  }
  .offer-card:hover {
    border-color: var(--line2);
    background: var(--surf2);
  }
  .offer-card.selected {
    border-color: var(--amber);
    background: var(--surf2);
    box-shadow: inset 2px 0 0 var(--amber);
  }
  .offer-card.out-policy {
    background: var(--bad-soft-subtle);
  }
  .offer-card.out-policy.selected {
    border-color: var(--bad);
    box-shadow: inset 2px 0 0 var(--bad);
  }
  .offer-card.mine {
    border-color: var(--mine-line);
    background: var(--mine-bg);
  }
  .oc-top {
    display: flex;
    align-items: center;
    gap: 0.48rem;
    min-width: 0;
  }
  .oc-state {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    flex-shrink: 0;
  }
  .oc-state.locked {
    color: var(--amber);
  }
  .oc-state.probed,
  .oc-state.unlocked {
    color: var(--ok);
  }
  .oc-state.mine-ico {
    padding: 0.05rem 0.34rem;
    border-radius: 4px;
    border: 1px solid var(--line2);
    color: var(--ink2);
    font-weight: 700;
  }
  .oc-title {
    flex: 1;
    min-width: 0;
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .oc-right {
    display: inline-flex;
    align-items: baseline;
    gap: 0.45rem;
    flex-shrink: 0;
  }
  .oc-fit {
    font-weight: 600;
  }
  .oc-price {
    font-size: 13.5px;
    font-weight: 700;
    white-space: nowrap;
  }
  .oc-price.mine {
    color: var(--ink);
  }
  .oc-preview {
    color: var(--ink2);
    line-height: 1.38;
    display: -webkit-box;
    line-clamp: 1;
    -webkit-line-clamp: 1;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .oc-preview.mut-italic {
    color: var(--mut2);
    font-style: italic;
  }
  .oc-preview.verified-line {
    color: var(--ink);
  }
  .oc-prefix {
    font-weight: 600;
    margin-right: 0.15rem;
  }
  .row-badge {
    display: inline-flex;
    align-items: center;
    padding: 0.05rem 0.36rem;
    border-radius: 4px;
    border: 1px solid var(--line2);
    font-size: 9.5px;
    font-weight: 700;
    letter-spacing: 0.04em;
    line-height: 1.3;
  }
  .row-badge.probed,
  .row-badge.unlocked {
    border-color: var(--ok-line);
    background: var(--ok-soft);
    color: var(--ok);
  }
  .row-badge.deny {
    border-color: var(--bad-line);
    background: var(--bad-soft);
    color: var(--bad);
  }
  .oc-meta {
    display: flex;
    align-items: center;
    gap: 0.32rem;
    flex-wrap: wrap;
    line-height: 1.35;
  }
  .oc-counterparty {
    max-width: 170px;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .empty-offers {
    padding: 2.2rem 1.2rem;
    display: flex;
    flex-direction: column;
    align-items: center;
    text-align: center;
    gap: 0.7rem;
  }
  .empty-acts {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .inspector-empty {
    padding: 2.5rem 1.4rem;
    display: flex;
    flex-direction: column;
    align-items: center;
    justify-content: center;
    text-align: center;
    gap: 0.55rem;
    flex: 1;
  }
  .ie-ico {
    width: 42px;
    height: 42px;
    border-radius: 10px;
    border: 1px solid var(--line2);
    background: var(--bg-deep);
    color: var(--amber);
    display: inline-flex;
    align-items: center;
    justify-content: center;
  }
  .m0 {
    margin: 0;
  }

  /* Full-Width Buyer Bids Pane */
  .bids-full {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .vb-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.48rem 0.85rem;
    border-bottom: 1px solid var(--line);
    letter-spacing: 0.04em;
    font-weight: 600;
  }
  .vb-list {
    display: flex;
    flex-direction: column;
    padding: 0.35rem 0.45rem 0.45rem;
    gap: 3px;
  }

  .ob-entry {
    border: 1px solid transparent;
    border-radius: 7px;
    overflow: hidden;
    transition: border-color 120ms var(--ease), background-color 120ms var(--ease);
  }
  .ob-entry:hover {
    border-color: var(--line2);
    background: var(--book-hover);
  }
  .ob-entry.expanded {
    border-color: var(--line2);
    background: var(--surf);
  }
  .ob-entry.out-policy {
    background: var(--bad-soft-subtle);
  }

  .ob-row {
    position: relative;
    overflow: hidden;
    padding: 0.52rem 0.65rem;
    display: grid;
    align-items: center;
    gap: 0.65rem;
    min-height: 54px;
  }
  .ob-row.bid {
    grid-template-columns: minmax(0, 1fr) 38px 62px auto;
  }

  .ob-depth {
    position: absolute;
    top: 3px;
    bottom: 3px;
    pointer-events: none;
    z-index: 0;
    border-radius: 4px;
  }
  .ob-depth.bid {
    right: 0;
    background: linear-gradient(270deg, var(--ok-soft) 0%, transparent 100%);
  }
  .ob-depth.over-bid {
    right: 0;
    background: linear-gradient(270deg, var(--bad-soft) 0%, transparent 100%);
  }

  .ob-main,
  .ob-fit,
  .ob-price,
  .ob-acts {
    position: relative;
    z-index: 1;
  }
  .ob-main {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.16rem;
  }
  .ob-title-btn {
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    font-size: 13.5px;
    font-weight: 500;
    line-height: 1.32;
    color: var(--ink);
    cursor: pointer;
    display: -webkit-box;
    line-clamp: 2;
    -webkit-line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .ob-title-btn:hover {
    color: var(--amber);
  }
  .ob-meta {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    flex-wrap: wrap;
    line-height: 1.3;
  }
  .ob-fit {
    font-weight: 600;
    text-align: right;
    white-space: nowrap;
  }
  .ob-price {
    font-size: 13.5px;
    font-weight: 700;
    white-space: nowrap;
  }
  .ob-row.bid .ob-price {
    text-align: right;
  }
  .ob-acts {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    flex-shrink: 0;
  }

  .ob-drawer {
    padding: 0.65rem 0.78rem 0.75rem;
    background: var(--bg-deep);
    border-top: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  /* Real Deals SVG + Re-Rating List */
  .deals-chart-wrap {
    padding: 0.75rem 0.9rem;
    display: flex;
    flex-direction: column;
    align-items: stretch;
    gap: 0.75rem;
  }
  .deals-rate-list {
    border-top: 1px solid var(--line);
    padding-top: 0.55rem;
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .dr-row {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    padding: 0.35rem 0.5rem;
    border-radius: 7px;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    flex-wrap: wrap;
  }
  .muted-bar {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
    padding: 0.45rem 0.9rem;
    background: var(--bg-deep);
    border-bottom: 1px solid var(--line);
  }
  .muted-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    padding: 0.12rem 0.45rem;
    border-radius: 6px;
    border: 1px solid var(--line2);
    background: var(--surf);
  }
  .it-preview-box {
    margin-top: 0.65rem;
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .it-prev-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .book-svg {
    width: 100%;
    height: 224px;
    display: block;
  }
  .grid-line {
    stroke: var(--line);
    stroke-width: 1;
  }
  .zero-line {
    stroke: var(--line2);
    stroke-width: 1.25;
  }
  .axis-lbl {
    fill: var(--mut2);
    font-size: 10px;
  }
  .axis-lbl.ok {
    fill: var(--ok);
  }
  .axis-lbl.amber {
    fill: var(--amber);
  }
  .q-row {
    cursor: pointer;
  }
  .deal-bar {
    opacity: 0.58;
    transition: opacity 130ms var(--ease);
  }
  .deal-bar.hot,
  .q-row:hover .deal-bar {
    opacity: 0.95;
  }
  .deal-bar.earned {
    fill: var(--ok);
  }
  .deal-bar.spent {
    fill: var(--amber);
  }

  /* Lower Workspace Dock (full width) */
  .lower-deck {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 0.95rem;
    align-items: start;
  }
  .bp-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0 0.9rem;
    min-height: 46px;
    border-bottom: 1px solid var(--line);
    flex-wrap: wrap;
  }
  .dock-tabs {
    display: flex;
    align-items: center;
    gap: 1.05rem;
    overflow-x: auto;
  }
  .dock-tabs button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 0.72rem 0.05rem;
    font-size: 13px;
    font-weight: 500;
    color: var(--mut);
    cursor: pointer;
    white-space: nowrap;
    transition: color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .dock-tabs button:hover {
    color: var(--ink2);
  }
  .dock-tabs button.on {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }

  /* My Shelf Dense Table */
  .table-head {
    display: grid;
    grid-template-columns: minmax(0, 1.45fr) 68px minmax(0, 1.15fr) 72px 58px;
    gap: 0.5rem;
    padding: 0.45rem 0.9rem;
    border-bottom: 1px solid var(--line);
    background: var(--bg-deep);
  }
  .shelf-table,
  .dock-list {
    display: flex;
    flex-direction: column;
  }
  .st-group,
  .dock-item {
    border-bottom: 1px solid var(--line);
  }
  .st-group:last-child,
  .dock-item:last-child {
    border-bottom: 0;
  }
  .st-row {
    display: grid;
    grid-template-columns: minmax(0, 1.45fr) 68px minmax(0, 1.15fr) 72px 58px;
    gap: 0.5rem;
    align-items: center;
    padding: 0.58rem 0.9rem;
    min-height: 46px;
    transition: background-color 140ms var(--ease);
  }
  .st-row:hover,
  .di-row:hover {
    background: var(--surf2);
  }
  .st-mem {
    display: flex;
    flex-direction: column;
    gap: 0.08rem;
    min-width: 0;
  }
  .mem-link {
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink);
    cursor: pointer;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .mem-link:hover {
    color: var(--amber);
  }
  .st-price {
    font-size: 13px;
    color: var(--ink);
  }
  .st-cond {
    color: var(--ink2);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .mini-switch {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.2rem 0.46rem;
    font-size: 11.5px;
    font-weight: 500;
    color: var(--mut);
    cursor: pointer;
  }
  .mini-switch.on {
    border-color: var(--ok-line);
    color: var(--ok);
  }
  .msw-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--mut2);
  }
  .mini-switch.on .msw-dot {
    background: var(--ok);
  }

  .inline-terms {
    padding: 0.7rem 0.9rem 0.8rem;
    background: var(--bg-deep);
    border-top: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .it-grid {
    display: grid;
    grid-template-columns: 92px repeat(3, minmax(0, 1fr));
    gap: 0.5rem;
  }
  .it-fld {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
    min-width: 0;
  }

  /* Standing Bids, Tools & Settled Deals Rows */
  .di-row {
    display: grid;
    grid-template-columns: 54px minmax(0, 1fr) 68px auto;
    gap: 0.6rem;
    align-items: center;
    padding: 0.58rem 0.9rem;
    min-height: 46px;
    transition: background-color 140ms var(--ease);
  }
  .side-tag {
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.04em;
  }
  .side-tag.tool {
    color: var(--ink2);
  }
  .di-main {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.08rem;
  }
  .di-title {
    font-size: 13.5px;
    font-weight: 500;
    color: var(--ink);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .di-sub {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    flex-wrap: wrap;
  }
  .di-price {
    font-size: 13px;
    font-weight: 600;
    text-align: right;
    color: var(--ink);
  }
  .di-acts {
    display: flex;
    align-items: center;
    gap: 0.4rem;
  }

  /* Shared Controls & Banners */
  .in-sm,
  .in-ta {
    width: 100%;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink);
    padding: 0.34rem 0.52rem;
    font-size: 12.5px;
  }
  .in-ta {
    resize: vertical;
    line-height: 1.45;
  }
  .w-sats {
    width: 78px;
    text-align: right;
  }
  .it-foot {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    flex-wrap: wrap;
  }
  .ml-auto {
    margin-left: auto;
  }
  .ml-inline {
    margin-left: 0.35rem;
  }

  .cedar-gate {
    display: flex;
    flex-direction: column;
    gap: 0.42rem;
    padding: 0.6rem 0.72rem;
    background: var(--bad-soft);
    border: 1px solid var(--bad-line);
    border-radius: 7px;
  }
  .cg-head {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    flex-wrap: wrap;
  }
  .cg-reasons {
    margin: 0;
    padding-left: 1.1rem;
    color: var(--bad-ink);
    line-height: 1.4;
  }
  .btn-danger {
    background: var(--danger-bg);
    color: var(--on-danger);
    border: 0;
    border-radius: 7px;
    padding: 0.32rem 0.7rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-danger:hover {
    background: var(--danger-hover);
  }
  .btn-danger:disabled {
    opacity: 0.45;
  }

  .box-pre {
    margin: 0;
    padding: 0.55rem 0.65rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 6px;
    font-size: 12px;
    color: var(--ok);
    white-space: pre-wrap;
    word-break: break-word;
  }

  .audit-buy-card {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.75rem 0.95rem;
    background: var(--ok-soft);
    border: 1px solid var(--ok-line);
    border-radius: var(--radius);
  }
  .abc-top {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    flex-wrap: wrap;
  }
  .abc-title {
    display: flex;
    flex-direction: column;
    gap: 0.1rem;
  }
  .abc-preview {
    margin: 0;
    padding: 0.45rem 0.6rem;
    border-radius: 6px;
    background: var(--surf);
    border: 1px solid var(--line);
    color: var(--ink2);
    line-height: 1.45;
  }
  .abc-foot {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .bb-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
  }
  .brc-banner {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    flex-wrap: wrap;
    padding: 0.62rem 0.9rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 10px;
    font-size: var(--text-sm);
  }
  .brc-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .row-act {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink2);
    padding: 0.24rem 0.56rem;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .row-act:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .row-act.pri {
    background: var(--amber);
    border-color: var(--amber);
    color: var(--on-amber);
    font-weight: 600;
  }
  .row-act.accent {
    border-color: var(--ok-line);
    color: var(--ok);
  }
  .row-act.warn-act {
    border-color: var(--bad-line);
    color: var(--bad);
  }
  .row-act.warn-act:hover {
    border-color: var(--bad);
    color: var(--on-danger);
    background: var(--danger-bg);
  }
  .row-act:disabled {
    opacity: 0.45;
  }

  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 0.4rem 0.82rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-pri.sm-btn {
    padding: 0.32rem 0.7rem;
    font-size: 12.5px;
  }
  .btn-pri:disabled {
    opacity: 0.45;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.38rem 0.72rem;
    font-size: var(--text-sm);
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-ghost:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12.5px;
    cursor: pointer;
  }
  .link-btn:hover {
    color: var(--ink);
  }
  .link-btn.amber {
    color: var(--amber);
  }
  .link-btn.bad {
    color: var(--bad);
  }

  .empty-sm {
    padding: 1.75rem 0.9rem;
    text-align: center;
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .r {
    text-align: right;
  }
  .xs {
    font-size: 11.5px;
  }
  .sm {
    font-size: var(--text-sm);
  }
  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  .bad {
    color: var(--bad);
  }
  .mut {
    color: var(--mut);
  }
  .mut2 {
    color: var(--mut2);
  }

  @media (max-width: 980px) {
    .offers-split {
      grid-template-columns: 1fr;
    }
    .offers-list-pane {
      border-right: 0;
    }
    .offers-split:not(.mobile-detail) .offers-inspector-pane {
      display: none;
    }
    .offers-split.mobile-detail .offers-list-pane {
      display: none;
    }
    .offers-inspector-pane {
      border-radius: 0 0 var(--radius) var(--radius);
    }
  }
  @media (max-width: 680px) {
    .ob-search {
      width: 100%;
    }
    .ob-row.bid {
      grid-template-columns: minmax(0, 1fr) auto auto;
    }
    .ob-row.bid .ob-fit {
      display: none;
    }
    .table-head {
      display: none;
    }
    .st-row {
      grid-template-columns: minmax(0, 1fr) auto auto;
    }
    .st-cond {
      display: none;
    }
    .it-grid {
      grid-template-columns: 1fr 1fr;
    }
    .di-row {
      grid-template-columns: 46px minmax(0, 1fr) auto auto;
    }
  }
</style>
