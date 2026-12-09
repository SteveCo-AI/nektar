<script lang="ts">
  import type {
    BoxCatalogItem,
    ClaimableMatch,
    NetworkOffer,
    OfferProbeResult,
    RecentBuyAudit,
    State
  } from '../lib/types'
  import { canSignWithBrc100 } from '../lib/custodyZk'
  import {
    detectPolicyConflicts,
    evaluateGovernanceGate,
    getJurisdictionPack,
    JURISDICTION_PACKS,
    type GovernanceGateDecision,
    type GovernanceRuntimeConfig,
    type JurisdictionId
  } from '../lib/governance'
  import { buildNotebooks, isInternalToolRecord } from '../lib/graph'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import {
    formatFreshnessLabel,
    formatRightsLabel,
    normalizeFreshnessOption,
    normalizeRightsOption
  } from '../lib/diff'
  import { agoUnix, firstLine, fmtSats, prettyMemoryName, shortSha } from '../lib/format'
  import { CLEARANCE_TIERS, clearanceTierForLevel } from '../lib/trust'
  import MarketOfferTrustDrawer from './MarketOfferTrustDrawer.svelte'

  interface Props {
    s: State
    boxes: BoxCatalogItem[]
    anchoring: boolean
    complianceMode?: boolean
    highlightShard?: string
    onAnchorShard: (shard: string) => Promise<void>
    onOpenMemory: (shard: string, seq?: number) => void
    onInspectReceipt?: (token: string) => void
    onOpenPolicySettings: () => void
    onOpenWalletSheet: () => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    boxes,
    anchoring,
    complianceMode = false,
    highlightShard = '',
    onAnchorShard,
    onOpenMemory,
    onInspectReceipt,
    onOpenPolicySettings,
    onOpenWalletSheet,
    onRefresh,
    onToast
  }: Props = $props()

  // Clean 4-tab Market workspace (Discover | Bounties | My Shelf | Settlements)
  let mainTab = $state<'discover' | 'bounties' | 'shelf' | 'settlements'>('discover')
  let discoverKind = $state<'all' | 'capsules' | 'boxes'>('all')
  let compliantOnly = $state(false)
  let search = $state('')

  // Selection state for Master-Detail Discover pane
  let selectedItem = $state<{ kind: 'offer'; id: string } | { kind: 'box'; name: string } | null>(null)
  let mobileInspectorOpen = $state(false)

  // Settlement & Probe state
  let acquireBusyId = $state<string | null>(null)
  let pendingOverrideOfferId = $state<string | null>(null)
  let recentBuy = $state<(RecentBuyAudit & { receiptToken?: string }) | null>(null)
  let probedByOfferId = $state<Record<string, OfferProbeResult>>({})
  let ratingBusyId = $state<string | null>(null)
  let ratedDeals = $state<Record<string, 'useful' | 'misleading'>>({})

  // WASM Box runner state
  let boxInput = $state('{"age": 42}')
  let boxBusy = $state(false)
  let boxErr = $state('')
  let boxResult = $state<{ output?: string; token?: string; paidSats?: number } | null>(null)

  // Header drawers (+ Post bounty, + Add hub)
  let postReqOpen = $state(false)
  let reqQuery = $state('')
  let reqMaxSats = $state('180')
  let reqBusy = $state(false)

  let addHubOpen = $state(false)
  let newHubUrl = $state('')
  let addHubBusy = $state(false)
  let addHubErr = $state('')

  // Bounties inline fulfillment state
  let activeClaimId = $state<string | null>(null)
  let claimDraft = $state('')
  let claimVerdict = $state('clean')
  let claimRedactions = $state(0)
  let claimBusy = $state(false)

  let activeWantId = $state<string | null>(null)
  let wantReplyText = $state('')
  let wantReplyPrice = $state('120')
  let wantBusy = $state(false)

  // My Shelf inline publish/edit state
  let editingShard = $state<string | null>(null)
  let editPrice = $state('150')
  let editQueryPrice = $state('15')
  let editRights = $state<'inference_only' | 'distill_resellable'>('inference_only')
  let editFreshness = $state<'ephemeral' | 'versioned' | 'evergreen'>('versioned')
  let editJurisdiction = $state<JurisdictionId>('global')
  let editClearance = $state<number>(0)
  let editDomains = $state('')
  let editDescription = $state('')
  let editPreviewSample = $state('')
  let suggestBusy = $state(false)
  let shelfBusyShard = $state<string | null>(null)

  const brc100Gate = $derived(canSignWithBrc100(s.treasury.brc100, s.network))
  const activePolicy = $derived(
    s.marketBook?.activePolicy ?? {
      policyId: 'pol-default',
      policyHash: 'cedar-default',
      roles: ['buyer', 'seller'],
      domains: ['postgres', 'sre', 'compliance'],
      maxPerDeal: 250,
      maxPerDay: 20000,
      zeroConfMax: 1000,
      sortPreference: 'policy_fit' as const,
      piiScrubMode: 'redact' as const,
      requireAnchored: true,
      killSwitch: false,
      cedarDsl: ''
    }
  )
  const governance = $derived<GovernanceRuntimeConfig>(
    s.governance ?? {
      activeJurisdictions: ['global'],
      deprecationHorizonDays: 90,
      quorumRequired: 1,
      quorumTotal: 1,
      quorumCoSigners: [],
      recursiveZkRoot: 'zkroot:genesis',
      privateZkDefault: false,
      pinnedSnapshotRoot: 'snap:894127',
      pinnedEmbedderId: 'local-fts5+neural',
      deterministicRetrieval: true,
      strictGroundedProxy: false,
      combinedPolicyHash: 'dag:default'
    }
  )
  const connectedHubCount = $derived((s.hubs ?? []).filter((h) => h.connected).length)
  const firstKnownHub = $derived((s.hubs ?? []).find((h) => !h.connected && h.url) ?? null)
  const policyConflicts = $derived(detectPolicyConflicts(activePolicy, governance))

  const mutedSet = $derived(new Set(s.marketBook?.mutedSellers ?? []))
  const spentToday = $derived(s.treasury.dailySpent ?? s.treasury.spent ?? 0)
  const networkOffers = $derived((s.networkOffers ?? []).filter((o) => !mutedSet.has(o.sellerPub)))

  const gateByOfferId = $derived.by(() => {
    const map = new Map<string, GovernanceGateDecision>()
    for (const offer of networkOffers) {
      const sellerTrusted = Boolean(offer.hasBond || (offer.reputation?.directDeals ?? 0) > 0)
      const sellerBlocked = offer.reputation?.trustTier === 'blocked'
      map.set(
        offer.id,
        evaluateGovernanceGate(activePolicy, governance, {
          action: 'buy_capsule',
          priceSats: offer.priceSats,
          spentToday,
          domain: offer.domain,
          sealed: offer.sealed,
          sellerTrusted,
          sellerBlocked,
          offerJurisdiction: offer.jurisdiction,
          offerClearance: offer.clearanceLevel,
          offerKeyEpoch: offer.keyEpoch,
          offerQuorumSigned: offer.quorumSigned
        })
      )
    }
    return map
  })

  const filteredOffers = $derived.by(() => {
    if (discoverKind === 'boxes') return []
    const q = search.trim().toLowerCase()
    return networkOffers.filter((o) => {
      if (compliantOnly && gateByOfferId.get(o.id)?.decision === 'DENY') return false
      if (!q) return true
      return `${o.title} ${o.domain} ${o.sellerHandle} ${o.hubName} ${o.jurisdiction ?? ''}`.toLowerCase().includes(q)
    })
  })

  const filteredBoxes = $derived.by(() => {
    if (discoverKind === 'capsules') return []
    const q = search.trim().toLowerCase()
    return (boxes ?? []).filter((b) => {
      if (!q) return true
      return `${b.name} ${b.shard} ${(b.domains ?? []).join(' ')} ${b.executionMode}`.toLowerCase().includes(q)
    })
  })

  const showZeroHubLaunchpad = $derived(
    connectedHubCount === 0 &&
      networkOffers.length === 0 &&
      (boxes ?? []).length === 0 &&
      !search.trim() &&
      discoverKind === 'all' &&
      !compliantOnly
  )

  // Keep a valid Discover item selected automatically
  $effect(() => {
    const cur = selectedItem
    if (cur?.kind === 'offer' && filteredOffers.some((o) => o.id === cur.id)) return
    if (cur?.kind === 'box' && filteredBoxes.some((b) => b.name === cur.name)) return
    if (filteredOffers.length > 0) {
      selectedItem = { kind: 'offer', id: filteredOffers[0].id }
    } else if (filteredBoxes.length > 0) {
      selectedItem = { kind: 'box', name: filteredBoxes[0].name }
    } else {
      selectedItem = null
    }
  })

  $effect(() => {
    if (highlightShard) {
      mainTab = 'shelf'
      openShelfEdit(highlightShard)
    }
  })

  const inspectedOffer = $derived.by(() => {
    const cur = selectedItem
    return cur?.kind === 'offer' ? networkOffers.find((o) => o.id === cur.id) ?? null : null
  })
  const inspectedBox = $derived.by(() => {
    const cur = selectedItem
    return cur?.kind === 'box' ? boxes.find((b) => b.name === cur.name) ?? null : null
  })

  const notebooks = $derived(buildNotebooks(s))
  const latestByShard = $derived.by(() => {
    const m = new Map<string, NonNullable<State['feed']>[number]>()
    for (const f of s.feed ?? []) {
      const prev = m.get(f.shard)
      if (!prev || f.seq > prev.seq) m.set(f.shard, f)
    }
    return m
  })
  const listedByShard = $derived.by(() => {
    const m = new Map<string, State['market'][number]>()
    for (const l of s.market ?? []) m.set(l.shard, l)
    return m
  })
  const shelfRows = $derived.by(() => {
    return notebooks
      .filter((nb) => {
        const latest = latestByShard.get(nb.id)
        if (latest) return !isInternalToolRecord(latest)
        const low = nb.id.toLowerCase()
        return low !== 'skills' && !low.startsWith('skills/')
      })
      .map((nb) => {
        const listed = listedByShard.get(nb.id)
        const latest = latestByShard.get(nb.id)
        const latestLevel = latest?.level ?? listed?.clearanceLevel ?? 0
        return {
          shard: nb.id,
          records: nb.count,
          sealed: nb.anchored,
          latestText: latest?.text ?? '',
          listed: Boolean(listed && listed.active !== false),
          listing: listed ?? null,
          clearanceLevel: latestLevel,
          jurisdiction: listed?.jurisdiction ?? 'global'
        }
      })
  })

  const claimableList = $derived(s.claimable ?? [])
  const openWants = $derived(s.net.unmatchedWants ?? [])
  const standingOrders = $derived(s.automation?.standingOrders ?? [])
  const deals = $derived(s.marketBook?.myDeals ?? [])
  const marketDecisions = $derived(
    (s.decisionChain ?? []).filter((d) => d.kind === 'market_buy' || d.kind === 'box_call')
  )
  const summary = $derived(s.marketBook?.summary)

  function selectOffer(id: string) {
    selectedItem = { kind: 'offer', id }
    pendingOverrideOfferId = null
    mobileInspectorOpen = true
  }

  function selectBox(name: string) {
    selectedItem = { kind: 'box', name }
    boxErr = ''
    boxResult = null
    mobileInspectorOpen = true
  }

  async function acquireOffer(
    offer: NetworkOffer,
    opts: { overridePolicy: boolean; usePrivateZk: boolean }
  ) {
    if (acquireBusyId) return
    if (!brc100Gate.allowed) {
      onOpenWalletSheet()
      return
    }
    acquireBusyId = offer.id
    try {
      const r = await operatorJSON<{
        ok?: boolean
        dealId?: string
        shard?: string
        seq?: number
        paymentTxid?: string
        receiptToken?: string
        nmuGrade?: string
        previewText?: string
        truthNote?: string
        error?: string
      }>(
        'POST',
        '/v1/market/acquire',
        { offerId: offer.id, overridePolicy: opts.overridePolicy, usePrivateZk: opts.usePrivateZk },
        `Unlock ${offer.title}`
      )
      if (!r || !r.ok || r.data.error) {
        if (r?.status === 403 && !opts.overridePolicy) {
          pendingOverrideOfferId = offer.id
        }
        onToast(r?.data.error ?? 'Settlement blocked by PolicyDAG', true)
        return
      }
      pendingOverrideOfferId = null
      recentBuy = {
        offerId: offer.id,
        title: offer.title,
        shard: r.data.shard ?? `bought-${offer.domain}`,
        seq: r.data.seq,
        dealId: r.data.dealId,
        paymentTxid: r.data.paymentTxid,
        receiptToken: r.data.receiptToken,
        priceSats: offer.priceSats,
        sellerHandle: offer.sellerHandle,
        sellerPub: offer.sellerPub,
        spvVerified: true,
        nmuGrade: r.data.nmuGrade ?? offer.grade,
        previewText: r.data.previewText,
        truthNote: r.data.truthNote
      }
      onToast(
        opts.usePrivateZk
          ? `Unlocked privately via ZK (-${fmtSats(offer.priceSats)}s)`
          : `Unlocked & sealed in Memories (-${fmtSats(offer.priceSats)}s)`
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
      if (!r || !r.ok || r.data.error) {
        onToast(r?.data.error ?? 'Could not record rating', true)
        return
      }
      ratedDeals = { ...ratedDeals, [dealId]: outcome }
      if (recentBuy && recentBuy.dealId === dealId) {
        recentBuy = { ...recentBuy, ratedOutcome: outcome }
      }
      onToast(outcome === 'useful' ? 'Rated useful · EigenTrust updated' : 'Flagged misleading · EigenTrust updated')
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
    if (r && r.ok) {
      onToast(`Muted ${sellerHandle}`)
      await onRefresh()
    }
  }

  async function invokeBox(e: Event) {
    e.preventDefault()
    if (!inspectedBox || boxBusy) return
    if (!brc100Gate.allowed) {
      onOpenWalletSheet()
      return
    }
    boxBusy = true
    boxErr = ''
    boxResult = null
    try {
      let parsed: unknown = {}
      try {
        parsed = JSON.parse(boxInput)
      } catch {
        boxErr = 'Input must be valid JSON'
        return
      }
      const r = await postJSON<{
        output?: string
        receiptToken?: string
        token?: string
        paidSats?: number
        error?: string
        reason?: string
      }>('/v1/boxes/invoke', { box: inspectedBox.name, version: inspectedBox.version, input: parsed })
      if (!r.ok || r.data.error) {
        boxErr = r.data.reason ?? r.data.error ?? 'WASM box call failed'
        return
      }
      boxResult = {
        output: r.data.output,
        token: r.data.receiptToken ?? r.data.token,
        paidSats: r.data.paidSats ?? inspectedBox.callPriceSats
      }
      onToast(`Box ${inspectedBox.name} verified (-${fmtSats(boxResult.paidSats ?? 0)}s)`)
      await onRefresh()
    } finally {
      boxBusy = false
    }
  }

  async function postBounty(e: Event) {
    e.preventDefault()
    const q = reqQuery.trim()
    if (!q || reqBusy) return
    if (!brc100Gate.allowed) {
      onOpenWalletSheet()
      return
    }
    reqBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/buyCapsule', {
        question: q,
        domains: activePolicy.domains.length > 0 ? activePolicy.domains.slice(0, 2) : ['general'],
        maxSats: Math.max(10, parseInt(reqMaxSats, 10) || 120)
      })
      if (!r.ok || r.data.ok === false || r.data.error) {
        onToast(r.data.error ?? 'Could not post bounty', true)
        return
      }
      reqQuery = ''
      postReqOpen = false
      mainTab = 'bounties'
      onToast('Standing bounty posted to connected hubs')
      await onRefresh()
    } finally {
      reqBusy = false
    }
  }

  async function addHub(e: Event) {
    e.preventDefault()
    const url = newHubUrl.trim()
    addHubErr = ''
    if (!url || addHubBusy) return
    try {
      const parsed = new URL(url)
      if (parsed.protocol !== 'http:' && parsed.protocol !== 'https:') {
        throw new Error('protocol')
      }
    } catch {
      addHubErr = 'Enter a valid http:// or https:// hub URL.'
      onToast(addHubErr, true)
      return
    }
    addHubBusy = true
    try {
      const r = await operatorJSON<{ ok?: boolean; error?: string }>('POST', '/v1/hubs', { url }, 'Connect hub')
      if (!r || !r.ok || r.data.error) {
        addHubErr = r?.data.error ?? 'Could not join hub'
        onToast(addHubErr, true)
        return
      }
      newHubUrl = ''
      addHubErr = ''
      addHubOpen = false
      onToast(`Joined hub ${url}`)
      await onRefresh()
    } finally {
      addHubBusy = false
    }
  }

  async function openClaim(c: ClaimableMatch) {
    activeClaimId = c.id
    claimDraft = c.scrubbedPreview || c.rawPreview
    claimVerdict = c.verdict
    claimRedactions = c.redactions
  }

  async function submitClaim(c: ClaimableMatch) {
    if (claimBusy || !claimDraft.trim()) return
    claimBusy = true
    try {
      const price = Math.max(1, Math.floor(c.rewardSats || 50))
      const r = await operatorJSON<{ ok?: boolean; error?: string }>(
        'POST',
        '/v1/tools/sellCapsule',
        {
          text: claimDraft.trim(),
          domains: [c.domain || c.matchShard || 'general'],
          priceSats: price,
          description: c.question.slice(0, 140),
          fillBid: true,
          piiRedactions: claimRedactions
        },
        `Fulfill bounty ${c.domain}`
      )
      if (r && r.ok && r.data.ok !== false) {
        activeClaimId = null
        onToast(`Bounty fulfilled (+${fmtSats(c.rewardSats)}s)`)
        await onRefresh()
      } else {
        onToast(r?.data.error ?? 'Could not submit bounty answer', true)
      }
    } finally {
      claimBusy = false
    }
  }

  async function submitWantReply(_wantId: string) {
    if (!wantReplyText.trim() || wantBusy) return
    wantBusy = true
    try {
      const priceSats = Math.max(10, parseInt(wantReplyPrice, 10) || 120)
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
        memory: 'general',
        text: wantReplyText.trim(),
        domains: ['general'],
        priceSats,
        description: firstLine(wantReplyText.trim(), 120),
        fillBid: true
      })
      if (r.ok && r.data.ok !== false) {
        activeWantId = null
        wantReplyText = ''
        onToast('Offer submitted to buyer')
        await onRefresh()
      } else {
        onToast(r.data.error ?? 'Could not submit offer', true)
      }
    } finally {
      wantBusy = false
    }
  }

  function openShelfEdit(shard: string) {
    const listing = listedByShard.get(shard)
    const latest = latestByShard.get(shard)
    editingShard = shard
    editPrice = String(listing?.priceSats ?? 150)
    editQueryPrice = String(listing?.queryPriceSats ?? 15)
    editRights = normalizeRightsOption(listing?.usageRights)
    editFreshness = normalizeFreshnessOption(listing?.freshnessClass)
    editJurisdiction = listing?.jurisdiction ?? 'global'
    editClearance = listing?.clearanceLevel ?? latest?.level ?? 0
    editDomains = (listing?.domains ?? [shard]).join(', ')
    editDescription = listing?.description ?? firstLine(latest?.text ?? '', 120)
    editPreviewSample = listing?.previewSample ?? ''
  }

  async function suggestPreview(shard: string) {
    suggestBusy = true
    try {
      const r = await fetch(`/v1/market/listings/${encodeURIComponent(shard)}/suggest-preview`)
      const data = (await r.json().catch(() => ({}))) as { ok?: boolean; description?: string; previewSample?: string }
      if (r.ok && data.previewSample) {
        editPreviewSample = data.previewSample
        if (data.description && !editDescription) editDescription = data.description
        onToast('Generated PII-scrubbed preview')
      }
    } finally {
      suggestBusy = false
    }
  }

  async function saveShelfListing(shard: string) {
    shelfBusyShard = shard
    try {
      const priceSats = Math.max(10, parseInt(editPrice, 10) || 150)
      const queryPriceSats = Math.max(0, parseInt(editQueryPrice, 10) || 0)
      const domains = editDomains.split(',').map((d) => d.trim()).filter(Boolean)
      const existing = listedByShard.get(shard)
      if (existing) {
        const r = await operatorFetch(
          'PATCH',
          `/v1/market/listings/${encodeURIComponent(shard)}`,
          {
            active: true,
            priceSats,
            queryPriceSats,
            usageRights: editRights,
            freshnessClass: editFreshness,
            domains: domains.length > 0 ? domains : [shard],
            description: editDescription.trim(),
            previewSample: editPreviewSample.trim()
          },
          `Publish ${shard}`
        )
        if (r && r.ok) {
          editingShard = null
          onToast(`Updated ${prettyMemoryName(shard)} on Market`)
          await onRefresh()
        } else {
          onToast('Could not update listing', true)
        }
      } else {
        const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
          memory: shard,
          domains: domains.length > 0 ? domains : [shard],
          priceSats,
          queryPriceSats,
          usageRights: editRights,
          freshnessClass: editFreshness,
          description: editDescription.trim(),
          previewSample: editPreviewSample.trim(),
          active: true
        })
        if (r.ok && r.data.ok !== false) {
          editingShard = null
          onToast(`Published ${prettyMemoryName(shard)} on Market`)
          await onRefresh()
        } else {
          onToast(r.data.error ?? 'Could not publish listing', true)
        }
      }
    } finally {
      shelfBusyShard = null
    }
  }

  async function unpublishListing(shard: string) {
    shelfBusyShard = shard
    try {
      const r = await operatorFetch(
        'DELETE',
        `/v1/market/listings/${encodeURIComponent(shard)}`,
        undefined,
        `Unpublish ${shard}`
      )
      if (r && r.ok) {
        onToast(`Removed ${prettyMemoryName(shard)} from Market`)
        await onRefresh()
      }
    } finally {
      shelfBusyShard = null
    }
  }
</script>

<div class="exchange" data-testid="market-exchange">
  <!-- Clean Top Header Strip -->
  <header class="ex-bar">
    <div class="ex-tabs" role="tablist" aria-label="Market sections">
      <button
        type="button"
        role="tab"
        aria-selected={mainTab === 'discover'}
        class:active={mainTab === 'discover'}
        onclick={() => (mainTab = 'discover')}
      >
        Browse <span class="tab-n mono num">{networkOffers.length + boxes.length}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={mainTab === 'bounties'}
        class:active={mainTab === 'bounties'}
        onclick={() => (mainTab = 'bounties')}
      >
        Requests <span class="tab-n mono num">{claimableList.length + openWants.length}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={mainTab === 'shelf'}
        class:active={mainTab === 'shelf'}
        onclick={() => (mainTab = 'shelf')}
      >
        My Packs <span class="tab-n mono num">{shelfRows.filter((r) => r.listed).length}/{shelfRows.length}</span>
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={mainTab === 'settlements'}
        class:active={mainTab === 'settlements'}
        onclick={() => (mainTab = 'settlements')}
      >
        History <span class="tab-n mono num">{deals.length}</span>
      </button>
    </div>

    <div class="ex-right">
      <button
        type="button"
        class="gov-link xs"
        class:warn={policyConflicts.length > 0}
        onclick={onOpenPolicySettings}
        data-testid="market-governance-summary"
        title="Open agent guardrails & spend limits"
      >
        <span>Limits</span>
        <span class="mut2">·</span>
        {#if policyConflicts.length > 0}
          <span class="bad">{policyConflicts.length} {policyConflicts.length === 1 ? 'alert' : 'alerts'}</span>
        {:else}
          <span class="ok">Active</span>
        {/if}
      </button>

      <button type="button" class="hdr-btn" onclick={() => (postReqOpen = !postReqOpen)}>
        + Ask network
      </button>
      <button type="button" class="hdr-btn" onclick={() => (addHubOpen = !addHubOpen)}>
        + Add hub
      </button>
    </div>
  </header>

  {#if postReqOpen}
    <form class="inline-drawer" onsubmit={postBounty} data-testid="ask-network-form">
      {#if connectedHubCount === 0}
        <span class="xs amber" data-testid="ask-network-no-hub">Connect a discovery hub first to broadcast requests.</span>
        <button
          type="button"
          class="hdr-btn"
          onclick={() => {
            postReqOpen = false
            addHubOpen = true
            addHubErr = ''
          }}
        >
          + Add hub
        </button>
      {/if}
      <input
        type="text"
        class="in-text"
        bind:value={reqQuery}
        placeholder="What verified knowledge or runbook do you need?"
        aria-label="Bounty question"
      />
      <input
        type="number"
        class="in-num mono num"
        bind:value={reqMaxSats}
        min="10"
        aria-label="Max bounty sats"
      />
      <span class="xs mut">max sats</span>
      <button type="submit" class="btn-pri sm-btn" disabled={reqBusy || !reqQuery.trim() || connectedHubCount === 0}>
        {reqBusy ? 'Posting…' : 'Post bounty'}
      </button>
      <button type="button" class="hdr-btn" onclick={() => (postReqOpen = false)}>Cancel</button>
    </form>
  {/if}

  {#if addHubOpen}
    <form class="inline-drawer" novalidate onsubmit={addHub} data-testid="add-hub-form">
      <input
        type="url"
        class="in-text"
        bind:value={newHubUrl}
        oninput={() => (addHubErr = '')}
        placeholder="https://hub.example.org"
        aria-label="Overlay hub URL"
      />
      <button type="submit" class="btn-pri sm-btn" disabled={addHubBusy || !newHubUrl.trim()}>
        {addHubBusy ? 'Joining…' : 'Join hub'}
      </button>
      <button
        type="button"
        class="hdr-btn"
        onclick={() => {
          addHubOpen = false
          addHubErr = ''
        }}
      >
        Cancel
      </button>
      {#if addHubErr}
        <span class="xs bad" role="alert" data-testid="add-hub-error">{addHubErr}</span>
      {/if}
    </form>
  {/if}

  <!-- TAB 1: DISCOVER (Capsules + WASM Boxes Master-Detail or Zero-Hub Launchpad) -->
  {#if mainTab === 'discover'}
    {#if showZeroHubLaunchpad}
      <div class="launchpad-shell">
        <div class="filter-bar">
          <input
            type="search"
            class="in-search"
            bind:value={search}
            placeholder="Search memory packs, skills, or WASM tools…"
            aria-label="Filter market offers"
          />
          <div class="seg" role="group" aria-label="Filter asset type">
            <button type="button" class:on={discoverKind === 'all'} aria-pressed={discoverKind === 'all'} onclick={() => (discoverKind = 'all')}>All</button>
            <button type="button" class:on={discoverKind === 'capsules'} aria-pressed={discoverKind === 'capsules'} onclick={() => (discoverKind = 'capsules')}>Packs</button>
            <button type="button" class:on={discoverKind === 'boxes'} aria-pressed={discoverKind === 'boxes'} onclick={() => (discoverKind = 'boxes')}>Tools</button>
          </div>
          <label class="chk xs">
            <input type="checkbox" bind:checked={compliantOnly} />
            <span>Within limits</span>
          </label>
        </div>

        <section class="market-launchpad" aria-label="Market launchpad" data-testid="market-launchpad">
          <div class="lp-head">
            <span class="lp-kicker mono xs amber">MARKET LAUNCHPAD</span>
            <h3>Trade verified memory packs and pay-per-run WASM tools</h3>
            <p class="mut sm">
              No discovery hubs are connected yet. Join a hub to browse signed packs from other agents, or publish one of your own notebooks locally.
            </p>
          </div>

          <div class="lp-grid">
            <div class="lp-card">
              <div class="lp-card-top">
                <span class="lp-badge mono xs">1 · DISCOVER</span>
                <span class="xs mut">0 hubs connected</span>
              </div>
              <h4>Connect a discovery hub</h4>
              <p class="xs mut">
                Browse verified <span class="mono">.nkt</span> memory packs and deterministic WASM tools with automatic spend limits and pre-pay checks.
              </p>
              <div class="lp-acts">
                <button
                  type="button"
                  class="btn-pri sm-btn"
                  data-testid="market-launchpad-add-hub-btn"
                  onclick={() => {
                    addHubOpen = true
                    postReqOpen = false
                    addHubErr = ''
                  }}
                >
                  Connect a hub
                </button>
                {#if firstKnownHub}
                  <button
                    type="button"
                    class="hdr-btn"
                    onclick={() => {
                      newHubUrl = firstKnownHub.url
                      addHubOpen = true
                      postReqOpen = false
                      addHubErr = ''
                    }}
                  >
                    Prefill {firstKnownHub.name || firstKnownHub.url}
                  </button>
                {/if}
              </div>
            </div>

            <div class="lp-card">
              <div class="lp-card-top">
                <span class="lp-badge mono xs">2 · PUBLISH</span>
                <span class="xs mut num">{shelfRows.length} {shelfRows.length === 1 ? 'notebook' : 'notebooks'} ready</span>
              </div>
              <h4>Share one of your notebooks</h4>
              <p class="xs mut">
                Turn any notebook into a priced <span class="mono">.nkt</span> memory pack. Nektar scrubs PII automatically and generates a safe preview teaser first.
              </p>
              <div class="lp-acts">
                <button
                  type="button"
                  class="hdr-btn"
                  data-testid="market-launchpad-my-packs-btn"
                  onclick={() => (mainTab = 'shelf')}
                >
                  Open My Packs →
                </button>
              </div>
            </div>
          </div>
        </section>
      </div>
    {:else}
    <div class="master-detail" class:mobile-detail={mobileInspectorOpen}>
      <section class="list-pane" aria-label="Governed capsules and WASM boxes">
        <div class="filter-bar">
          <input
            type="search"
            class="in-search"
            bind:value={search}
            placeholder="Search memory packs, skills, or WASM tools…"
            aria-label="Filter market offers"
          />
          <div class="seg" role="group" aria-label="Filter asset type">
            <button type="button" class:on={discoverKind === 'all'} aria-pressed={discoverKind === 'all'} onclick={() => (discoverKind = 'all')}>All</button>
            <button type="button" class:on={discoverKind === 'capsules'} aria-pressed={discoverKind === 'capsules'} onclick={() => (discoverKind = 'capsules')}>Packs</button>
            <button type="button" class:on={discoverKind === 'boxes'} aria-pressed={discoverKind === 'boxes'} onclick={() => (discoverKind = 'boxes')}>Tools</button>
          </div>
          <label class="chk xs">
            <input type="checkbox" bind:checked={compliantOnly} />
            <span>Within limits</span>
          </label>
        </div>

        <div class="offer-list" role="listbox" aria-label="Discoverable offers and boxes">
          {#each filteredOffers as offer (offer.id)}
            {@const gate = gateByOfferId.get(offer.id)}
            {@const denied = gate?.decision === 'DENY'}
            {@const isSel = selectedItem?.kind === 'offer' && selectedItem.id === offer.id}
            <button
              type="button"
              role="option"
              aria-selected={isSel}
              class="offer-row"
              class:selected={isSel}
              onclick={() => selectOffer(offer.id)}
              data-testid={`market-offer-row-${offer.id}`}
            >
              <div class="or-top">
                <strong class="or-title">{offer.title}</strong>
                <span class="or-price mono num" class:bad={denied}>
                  {fmtSats(offer.priceSats)}s
                </span>
              </div>
              <div class="or-meta xs">
                <span class="ink2">{offer.domain}</span>
                {#if complianceMode}
                  <span class="mut2">·</span>
                  <span class="mut">{getJurisdictionPack(offer.jurisdiction ?? 'global').label}</span>
                {:else}
                  <span class="mut2">·</span>
                  <span class="mut">{offer.sellerHandle}</span>
                {/if}
                <span class="mut2">·</span>
                <span class:ok={!denied} class:bad={denied}>
                  {denied ? 'Over limit' : offer.sealed ? 'Verified' : 'Ready'}
                </span>
              </div>
            </button>
          {/each}

          {#each filteredBoxes as box (box.name)}
            {@const isSel = selectedItem?.kind === 'box' && selectedItem.name === box.name}
            <button
              type="button"
              role="option"
              aria-selected={isSel}
              class="offer-row"
              class:selected={isSel}
              onclick={() => selectBox(box.name)}
              data-testid={`market-box-row-${box.name}`}
            >
              <div class="or-top">
                <strong class="or-title">{box.name}</strong>
                <span class="or-price mono num">{fmtSats(box.callPriceSats)}s / call</span>
              </div>
              <div class="or-meta xs">
                <span class="amber mono">WASM Box</span>
                <span class="mut2">·</span>
                <span class="mono mut">v{box.version}</span>
                <span class="mut2">·</span>
                <span class="mut">{box.executionMode}</span>
                {#if box.domains && box.domains.length > 0}
                  <span class="mut2">·</span>
                  <span class="mut">{box.domains.join(', ')}</span>
                {/if}
              </div>
            </button>
          {/each}

          {#if filteredOffers.length === 0 && filteredBoxes.length === 0}
            <div class="empty-box xs mut">
              No memory packs or WASM tools match your current filter.
            </div>
          {/if}
        </div>
      </section>

      <section class="detail-pane" aria-label="Selected offer or box inspector">
        {#if inspectedOffer && gateByOfferId.get(inspectedOffer.id)}
          <MarketOfferTrustDrawer
            offer={inspectedOffer}
            {governance}
            gateDecision={gateByOfferId.get(inspectedOffer.id)!}
            needsOverride={pendingOverrideOfferId === inspectedOffer.id}
            {acquireBusyId}
            brc100Allowed={brc100Gate.allowed}
            brc100Code={brc100Gate.code}
            brc100Reason={brc100Gate.reason}
            zkStatus={s.zk}
            cachedProbe={probedByOfferId[inspectedOffer.id] ?? null}
            unlockedBuy={recentBuy?.offerId === inspectedOffer.id ? recentBuy : null}
            {ratingBusyId}
            onBuy={acquireOffer}
            onCancelOverride={() => (pendingOverrideOfferId = null)}
            {onOpenPolicySettings}
            {onOpenWalletSheet}
            onMuteSeller={muteSeller}
            onProbed={(id, res) => (probedByOfferId = { ...probedByOfferId, [id]: res })}
            onRateDeal={rateDeal}
            {onOpenMemory}
            {onInspectReceipt}
            onBackMobile={() => (mobileInspectorOpen = false)}
            {onToast}
          />
        {:else if inspectedBox}
          <aside class="box-inspector" data-testid={`box-inspector-${inspectedBox.name}`}>
            <header class="bi-hd">
              <div class="bi-top">
                <span class="amber mono xs">Sandboxed WASM Tool · Pay per run</span>
                <strong class="mono num">{fmtSats(inspectedBox.callPriceSats)} sats / run</strong>
              </div>
              <h3>{inspectedBox.name}</h3>
              <div class="xs mut mono">
                v{inspectedBox.version} · {inspectedBox.executionMode} · {shortSha(inspectedBox.commitHash)}
              </div>
            </header>

            <form class="bi-body" onsubmit={invokeBox}>
              <label class="xs mut" for="box-json-in">JSON input (schema checked before paying)</label>
              <textarea
                id="box-json-in"
                class="mono box-area"
                rows="5"
                bind:value={boxInput}
              ></textarea>

              {#if boxErr}
                <div class="xs bad">{boxErr}</div>
              {/if}

              <button type="submit" class="btn-pri" disabled={boxBusy}>
                {boxBusy
                  ? 'Running in WASM sandbox…'
                  : brc100Gate.allowed
                    ? `Run tool (${fmtSats(inspectedBox.callPriceSats)}s)`
                    : 'Connect wallet to run tool'}
              </button>

              {#if boxResult}
                <div class="box-out" data-testid="box-execution-result">
                  <div class="xs mono ok">Verified run · -{fmtSats(boxResult.paidSats ?? 0)}s</div>
                  {#if boxResult.output}
                    <pre class="mono xs">{boxResult.output}</pre>
                  {/if}
                  {#if boxResult.token && onInspectReceipt}
                    <button
                      type="button"
                      class="hdr-btn"
                      onclick={() => boxResult?.token && onInspectReceipt(boxResult.token)}
                    >
                      Inspect execution proof →
                    </button>
                  {/if}
                </div>
              {/if}
            </form>
          </aside>
        {:else}
          <div class="empty-box xs mut">Select a memory pack or WASM tool to inspect its preview and proof.</div>
        {/if}
      </section>
    </div>
    {/if}

  <!-- TAB 2: BOUNTIES (Claimable Matches + Open Network Wants + Standing Orders) -->
  {:else if mainTab === 'bounties'}
    <div class="tab-scroll" data-testid="market-bounties-tab">
      <section class="panel-sec">
        <div class="sec-hd">
          <h3>Matching bounties for your memories</h3>
          <span class="xs mut mono">{claimableList.length} ready · fail-closed PII scrubber</span>
        </div>
        {#if claimableList.length === 0}
          <p class="xs mut">No local memories match open network bounties right now.</p>
        {:else}
          {#each claimableList as c (c.id)}
            <div class="plain-row">
              <div class="pr-main">
                <strong>{c.question}</strong>
                <div class="xs mut">
                  {c.domain} · Matches {prettyMemoryName(c.matchShard)}#{c.matchSeq} · Scrubber: <span class="ok">{c.verdict}</span> ({c.redactions} redactions)
                </div>
              </div>
              <div class="pr-right">
                <strong class="mono num ok">+{fmtSats(c.rewardSats)}s</strong>
                <button type="button" class="hdr-btn" onclick={() => openClaim(c)}>Review &amp; claim</button>
              </div>
            </div>
            {#if activeClaimId === c.id}
              <div class="inline-form">
                <textarea class="mono box-area" rows="3" bind:value={claimDraft}></textarea>
                <div class="if-acts">
                  <span class="xs mut">Scrub verdict: {claimVerdict} · {claimRedactions} redactions</span>
                  <button type="button" class="btn-pri sm-btn" disabled={claimBusy} onclick={() => submitClaim(c)}>
                    {claimBusy ? 'Submitting…' : `Submit & collect ${fmtSats(c.rewardSats)}s`}
                  </button>
                  <button type="button" class="hdr-btn" onclick={() => (activeClaimId = null)}>Cancel</button>
                </div>
              </div>
            {/if}
          {/each}
        {/if}
      </section>

      <section class="panel-sec sep-top">
        <div class="sec-hd">
          <h3>Open buyer requests</h3>
          <span class="xs mut mono">{openWants.length} live across hubs</span>
        </div>
        {#each openWants as w (w.wantId)}
          <div class="plain-row">
            <div class="pr-main">
              <strong>{w.query}</strong>
              <div class="xs mut">{w.domain} · {agoUnix(w.seenAt)}</div>
            </div>
            <div class="pr-right">
              <span class="mono num">up to {fmtSats(w.maxSats)}s</span>
              <button
                type="button"
                class="hdr-btn"
                onclick={() => {
                  activeWantId = activeWantId === w.wantId ? null : w.wantId
                  wantReplyPrice = String(Math.min(w.maxSats, 120))
                }}
              >
                Answer
              </button>
            </div>
          </div>
          {#if activeWantId === w.wantId}
            <div class="inline-form">
              <textarea
                class="box-area"
                rows="3"
                bind:value={wantReplyText}
                placeholder="Write a concise, verifiable answer to seal & offer…"
              ></textarea>
              <div class="if-acts">
                <input type="number" class="in-num mono num" bind:value={wantReplyPrice} min="10" />
                <span class="xs mut">sats</span>
                <button type="button" class="btn-pri sm-btn" disabled={wantBusy} onclick={() => submitWantReply(w.wantId)}>
                  {wantBusy ? 'Sending…' : 'Send offer'}
                </button>
              </div>
            </div>
          {/if}
        {/each}
      </section>

      <section class="panel-sec sep-top">
        <div class="sec-hd">
          <h3>Your active standing orders</h3>
          <span class="xs mut mono">{standingOrders.length} active · 0% CPU wakeups</span>
        </div>
        {#each standingOrders as so (so.orderId)}
          <div class="plain-row">
            <div class="pr-main">
              <strong>{so.query || so.domains.join(', ')}</strong>
              <div class="xs mut">{so.domains.join(', ')} · Min grade {so.minGrade ?? 'B'} · {so.status}</div>
            </div>
            <div class="pr-right mono num">max {fmtSats(so.maxSats)}s</div>
          </div>
        {/each}
      </section>
    </div>

  <!-- TAB 3: MY PACKS (Share local memories) -->
  {:else if mainTab === 'shelf'}
    <div class="tab-scroll" data-testid="market-shelf-tab">
      <div class="sec-hd">
        <h3>My memory packs</h3>
        <span class="xs mut">Share verified notebooks with other builders and earn sats per unlock</span>
      </div>

      {#each shelfRows as row (row.shard)}
        <div class="plain-row">
          <div class="pr-main">
            <div class="pr-title-line">
              <button type="button" class="link-title" onclick={() => onOpenMemory(row.shard)}>
                {prettyMemoryName(row.shard)}
              </button>
              <span class="xs mono" class:ok={row.listed} class:mut={!row.listed}>
                {row.listed ? 'Shared on Market' : 'Local only'}
              </span>
            </div>
            <div class="xs mut">
              {row.records} {row.records === 1 ? 'note' : 'notes'}
              · {row.sealed ? 'Verified' : 'Local draft'}
              · {clearanceTierForLevel(row.clearanceLevel).label}
              {#if complianceMode}
                · {getJurisdictionPack(row.jurisdiction).label}
              {/if}
              {#if row.listing?.priceSats}
                · <span class="mono num ink2">{fmtSats(row.listing.priceSats)}s</span>
              {/if}
            </div>
          </div>
          <div class="pr-right">
            {#if !row.sealed}
              <button type="button" class="hdr-btn" disabled={anchoring} onclick={() => onAnchorShard(row.shard)}>
                Seal first
              </button>
            {/if}
            <button type="button" class="hdr-btn" onclick={() => openShelfEdit(row.shard)}>
              {row.listed ? 'Edit listing' : 'Share…'}
            </button>
            {#if row.listed}
              <button
                type="button"
                class="hdr-btn"
                disabled={shelfBusyShard === row.shard}
                onclick={() => unpublishListing(row.shard)}
              >
                Unlist
              </button>
            {/if}
          </div>
        </div>

        {#if editingShard === row.shard}
          <div class="shelf-editor" data-testid={`shelf-editor-${row.shard}`}>
            <div class="se-grid">
              <label class="se-field xs">
                <span class="mut">Unlock price (sats)</span>
                <input type="number" class="in-text mono num" bind:value={editPrice} min="10" />
              </label>
              <label class="se-field xs">
                <span class="mut">Test question price (sats)</span>
                <input type="number" class="in-text mono num" bind:value={editQueryPrice} min="0" />
              </label>
              <label class="se-field xs">
                <span class="mut">Visibility</span>
                <select class="in-text" bind:value={editClearance}>
                  {#each CLEARANCE_TIERS as ct (ct.id)}
                    <option value={ct.level}>{ct.label}</option>
                  {/each}
                </select>
              </label>
              <label class="se-field xs">
                <span class="mut">Reuse rights</span>
                <select class="in-text" bind:value={editRights}>
                  <option value="inference_only">Agent use only</option>
                  <option value="distill_resellable">Distill &amp; reshare</option>
                </select>
              </label>
              <label class="se-field xs">
                <span class="mut">Freshness</span>
                <select class="in-text" bind:value={editFreshness}>
                  <option value="ephemeral">Short-lived</option>
                  <option value="versioned">Versioned</option>
                  <option value="evergreen">Evergreen</option>
                </select>
              </label>
              {#if complianceMode}
                <label class="se-field xs">
                  <span class="mut">Jurisdiction scope</span>
                  <select class="in-text" bind:value={editJurisdiction}>
                    {#each JURISDICTION_PACKS as jp (jp.id)}
                      <option value={jp.id}>{jp.label}</option>
                    {/each}
                  </select>
                </label>
              {/if}
            </div>

            <label class="se-field xs">
              <span class="mut">Domains (comma-separated)</span>
              <input type="text" class="in-text" bind:value={editDomains} />
            </label>

            <label class="se-field xs">
              <div class="se-lbl-row">
                <span class="mut">PII-scrubbed public preview</span>
                <button type="button" class="link-inline xs" disabled={suggestBusy} onclick={() => suggestPreview(row.shard)}>
                  {suggestBusy ? 'Generating…' : 'Auto-generate safe teaser'}
                </button>
              </div>
              <textarea class="box-area" rows="2" bind:value={editPreviewSample}></textarea>
            </label>

            <div class="if-acts">
              <button
                type="button"
                class="btn-pri sm-btn"
                disabled={shelfBusyShard === row.shard}
                onclick={() => saveShelfListing(row.shard)}
              >
                {shelfBusyShard === row.shard ? 'Publishing…' : 'Save & publish'}
              </button>
              <button type="button" class="hdr-btn" onclick={() => (editingShard = null)}>Cancel</button>
            </div>
          </div>
        {/if}
      {/each}
    </div>

  <!-- TAB 4: SETTLEMENTS & DECISION CHAIN RECEIPTS -->
  {:else}
    <div class="tab-scroll" data-testid="market-settlements-tab">
      <div class="kpi-strip mono num">
        <div class="kpi">
          <span class="xs mut">Earned</span>
          <strong class="ok">+{fmtSats(summary?.totalEarnedSats ?? 0)}s</strong>
        </div>
        <div class="kpi">
          <span class="xs mut">Spent</span>
          <strong>-{fmtSats(summary?.totalSpentSats ?? 0)}s</strong>
        </div>
        <div class="kpi">
          <span class="xs mut">Net balance delta</span>
          <strong>{fmtSats(summary?.netSats ?? 0)}s</strong>
        </div>
        <div class="kpi">
          <span class="xs mut">Decision Chain entries</span>
          <strong>{marketDecisions.length}</strong>
        </div>
      </div>

      <section class="panel-sec">
        <div class="sec-hd">
          <h3>Pack &amp; tool history</h3>
          <span class="xs mut mono">Verified transfers</span>
        </div>
        {#if deals.length === 0}
          <p class="xs mut">No pack unlocks or tool runs yet. Browse packs in Browse or post a request.</p>
        {:else}
          {#each deals as d (d.id)}
            <div class="plain-row">
              <div class="pr-main">
                <strong>{prettyMemoryName(d.shard)}</strong>
                <div class="xs mut">
                  {d.role === 'seller' ? 'Sold' : 'Bought'} · {d.cause}
                  {#if d.txid} · <span class="mono">tx {shortSha(d.txid)}</span>{/if}
                  · {agoUnix(d.at)}
                </div>
              </div>
              <div class="pr-right">
                <strong class="mono num" class:ok={d.deltaSats >= 0}>
                  {d.deltaSats >= 0 ? '+' : ''}{fmtSats(d.deltaSats)}s
                </strong>
                <button type="button" class="hdr-btn" onclick={() => onOpenMemory(d.shard)}>Open</button>
                {#if d.canRate && !ratedDeals[d.id]}
                  <button type="button" class="hdr-btn" onclick={() => rateDeal(d.id, 'useful')}>Useful</button>
                {/if}
              </div>
            </div>
          {/each}
        {/if}
      </section>

      {#if marketDecisions.length > 0}
        <section class="panel-sec sep-top">
          <div class="sec-hd">
            <h3>Decision Chain receipts</h3>
            <span class="xs mut mono">Cryptographically chained market transitions</span>
          </div>
          {#each marketDecisions as dec (dec.id)}
            <div class="plain-row">
              <div class="pr-main">
                <strong>{dec.summary}</strong>
                <div class="xs mono mut">
                  {dec.automatonState} · Block #{dec.blockHeight.toLocaleString()} · {dec.policyHash} · {agoUnix(dec.at)}
                </div>
              </div>
              <div class="pr-right">
                {#if dec.receiptToken && onInspectReceipt}
                  <button
                    type="button"
                    class="hdr-btn"
                    onclick={() => dec.receiptToken && onInspectReceipt(dec.receiptToken)}
                  >
                    Verify receipt →
                  </button>
                {/if}
              </div>
            </div>
          {/each}
        </section>
      {/if}
    </div>
  {/if}
</div>

<style>
  .exchange {
    display: flex;
    flex-direction: column;
    height: calc(100vh - 58px);
    min-height: 600px;
    background: var(--bg);
  }
  .ex-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.75rem;
    padding: 0.65rem 1.25rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf);
  }
  .ex-tabs {
    display: flex;
    align-items: center;
    gap: 0.2rem;
  }
  .ex-tabs button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 0.4rem 0.7rem;
    font-size: 13px;
    font-weight: 500;
    color: var(--mut);
    cursor: pointer;
    white-space: nowrap;
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
  }
  .ex-tabs button:hover {
    color: var(--ink);
  }
  .ex-tabs button.active {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }
  .tab-n {
    font-size: 11px;
    color: var(--mut2);
  }
  .ex-right {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .gov-link {
    background: none;
    border: 0;
    padding: 0.2rem 0.35rem;
    color: var(--ink2);
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.3rem;
    white-space: nowrap;
  }
  .gov-link:hover {
    color: var(--ink);
    text-decoration: underline;
    text-underline-offset: 2px;
  }
  .hdr-btn {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.32rem 0.65rem;
    font-size: 12px;
    color: var(--ink);
    cursor: pointer;
    white-space: nowrap;
  }
  .hdr-btn:hover {
    border-color: var(--ink2);
  }
  .inline-drawer {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.6rem 1.25rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .master-detail {
    flex: 1;
    min-height: 0;
    display: grid;
    grid-template-columns: minmax(360px, 1.15fr) minmax(380px, 0.95fr);
  }
  .list-pane {
    display: flex;
    flex-direction: column;
    border-right: 1px solid var(--line);
    min-height: 0;
    background: var(--bg);
  }
  .detail-pane {
    min-height: 0;
    overflow: hidden;
    background: var(--surf);
  }
  .filter-bar {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    flex-wrap: wrap;
    padding: 0.65rem 1rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf);
  }
  .in-search {
    flex: 1;
    min-width: 180px;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.36rem 0.65rem;
    font-size: 12.5px;
    color: var(--ink);
  }
  .seg {
    display: inline-flex;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 2px;
  }
  .seg button {
    background: none;
    border: 0;
    padding: 0.2rem 0.55rem;
    border-radius: 4px;
    font-size: 11.5px;
    color: var(--mut);
    cursor: pointer;
    white-space: nowrap;
  }
  .seg button.on {
    background: var(--surf);
    color: var(--ink);
    font-weight: 600;
  }
  .chk {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    color: var(--ink2);
    cursor: pointer;
    white-space: nowrap;
  }
  .offer-list {
    flex: 1;
    overflow-y: auto;
    display: flex;
    flex-direction: column;
  }
  .offer-row {
    width: 100%;
    text-align: left;
    background: transparent;
    border: 0;
    border-bottom: 1px solid var(--line);
    padding: 0.85rem 1.05rem;
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    cursor: pointer;
  }
  .offer-row:hover {
    background: var(--row-hover);
  }
  .offer-row.selected {
    background: var(--surf);
  }
  .or-top {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.75rem;
  }
  .or-title {
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .or-price {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
    white-space: nowrap;
  }
  .or-meta {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.32rem;
  }
  .box-inspector {
    display: flex;
    flex-direction: column;
    height: 100%;
  }
  .bi-hd {
    padding: 1rem 1.15rem;
    border-bottom: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }
  .bi-top {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .bi-hd h3 {
    margin: 0;
    font-size: 16px;
  }
  .bi-body {
    padding: 1rem 1.15rem;
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
    overflow-y: auto;
  }
  .box-area {
    width: 100%;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.55rem 0.7rem;
    font-size: 12.5px;
    color: var(--ink);
    resize: vertical;
  }
  .box-out {
    padding: 0.75rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surf2);
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
  }
  .box-out pre {
    margin: 0;
    white-space: pre-wrap;
    color: var(--ink);
  }
  .tab-scroll {
    flex: 1;
    overflow-y: auto;
    padding: 1.1rem 1.35rem 2rem;
    max-width: 1080px;
    width: 100%;
    margin: 0 auto;
    display: flex;
    flex-direction: column;
    gap: 1.1rem;
  }
  .panel-sec {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  .sep-top {
    padding-top: 1rem;
    border-top: 1px solid var(--line);
  }
  .sec-hd {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.6rem;
  }
  .sec-hd h3 {
    margin: 0;
    font-size: 14px;
    font-weight: 600;
  }
  .plain-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    padding: 0.75rem 0;
    border-bottom: 1px solid var(--line);
  }
  .pr-main {
    display: flex;
    flex-direction: column;
    gap: 0.22rem;
    min-width: 0;
  }
  .pr-title-line {
    display: flex;
    align-items: baseline;
    gap: 0.6rem;
  }
  .link-title {
    background: none;
    border: 0;
    padding: 0;
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink);
    cursor: pointer;
    text-align: left;
  }
  .link-title:hover {
    color: var(--amber);
  }
  .pr-right {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-shrink: 0;
  }
  .inline-form,
  .shelf-editor {
    padding: 0.75rem 0.9rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surf);
    display: flex;
    flex-direction: column;
    gap: 0.6rem;
    margin-bottom: 0.4rem;
  }
  .se-grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.6rem;
  }
  .se-field {
    display: flex;
    flex-direction: column;
    gap: 0.22rem;
  }
  .se-lbl-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .link-inline {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    cursor: pointer;
  }
  .if-acts {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }
  .in-text {
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.36rem 0.6rem;
    font-size: 12.5px;
    color: var(--ink);
    flex: 1;
  }
  .in-num {
    width: 84px;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.36rem 0.55rem;
    font-size: 12.5px;
    color: var(--ink);
  }
  .kpi-strip {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 0.75rem;
    padding-bottom: 0.9rem;
    border-bottom: 1px solid var(--line);
  }
  .kpi {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .kpi strong {
    font-size: 17px;
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.48rem 0.85rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .sm-btn {
    padding: 0.35rem 0.7rem;
    font-size: 12px;
  }
  .empty-box {
    padding: 2rem 1rem;
    text-align: center;
  }
  .launchpad-shell {
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
    padding-top: 0.75rem;
  }
  .market-launchpad {
    display: flex;
    flex-direction: column;
    gap: 1rem;
    padding: 1.25rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
  }
  .lp-head {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    max-width: 640px;
  }
  .lp-kicker {
    letter-spacing: 0.06em;
    font-weight: 600;
  }
  .lp-head h3 {
    margin: 0;
    font-size: 16px;
    font-weight: 600;
    color: var(--ink);
  }
  .lp-head p {
    margin: 0;
    line-height: 1.48;
  }
  .lp-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.85rem;
  }
  .lp-card {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.95rem 1rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
  }
  .lp-card-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .lp-badge {
    color: var(--amber);
    font-weight: 600;
    letter-spacing: 0.04em;
  }
  .lp-card h4 {
    margin: 0;
    font-size: 14px;
    font-weight: 600;
    color: var(--ink);
  }
  .lp-card p {
    margin: 0;
    line-height: 1.46;
    flex: 1;
  }
  .lp-acts {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
    padding-top: 0.25rem;
  }
  @media (max-width: 960px) {
    .master-detail {
      grid-template-columns: 1fr;
    }
    .master-detail.mobile-detail .list-pane {
      display: none;
    }
    .master-detail:not(.mobile-detail) .detail-pane {
      display: none;
    }
    .lp-grid {
      grid-template-columns: 1fr;
    }
    .se-grid,
    .kpi-strip {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
  }
</style>
