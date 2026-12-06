<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    BoxCatalogItem,
    ClaimableMatch,
    DealFeedEntry,
    PeerInfo,
    PulseSignal,
    State,
    VerifyReceiptPayload
  } from '../lib/types'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import { agoUnix, firstLine, fmtCompactSats, fmtSats, prettyMemoryName, shortHash } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    s: State
    pulse: PulseSignal | null
    modeRequest?: { mode: 'buy' | 'sell' | 'box'; domain?: string; sats?: number; seq: number } | null
    onInspectDeal: (d: DealFeedEntry) => void
    onInspectPeer: (p: PeerInfo) => void
    onOpenRepo: (repo: string, path?: string) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { s, pulse, modeRequest = null, onInspectDeal, onInspectPeer, onOpenRepo, onRefresh, onToast }: Props = $props()

  let mode = $state<'buy' | 'sell' | 'box'>('buy')
  let feedTab = $state<'explore' | 'boxes' | 'orders' | 'deals'>('explore')
  let search = $state('')
  let busy = $state(false)

  // Buy Capsule fields
  let buyQuestion = $state('')
  let buyDomain = $state('')
  let buyMaxSats = $state('100')

  // Sell Capsule fields (supports existing Memory OR fresh note)
  let sellSource = $state<'existing' | 'new'>('new')
  let sellText = $state('')
  let sellRepo = $state('')
  let sellDomain = $state('')
  let sellPrice = $state('50')

  // WASM Box Runner fields
  let boxes = $state<BoxCatalogItem[]>([])
  let boxesLoading = $state(false)
  let selectedBoxName = $state('')
  let boxInputJson = $state('{"age": 42}')
  let boxReceipt = $state<{ data: VerifyReceiptPayload; token: string } | null>(null)
  let boxError = $state('')

  // Inline claim fulfillment state (supports selecting any claimable[0..N])
  let activeClaim = $state<ClaimableMatch | null>(null)
  let claimDraft = $state('')
  let claimVerdict = $state('clean')
  let claimRedactions = $state(0)
  let claimBlockedRule = $state('')
  let claimBusy = $state(false)

  const repos = $derived(s.repos ?? [])
  const selectedSellRepo = $derived(repos.find((r) => r.repo === sellRepo) ?? null)

  function openClaim(m: ClaimableMatch) {
    activeClaim = m
    claimDraft = m.scrubbedPreview || m.rawPreview
    claimVerdict = m.verdict
    claimRedactions = m.redactions
    claimBlockedRule = ''
  }

  async function recheckClaim() {
    if (!claimDraft.trim()) return
    claimBusy = true
    try {
      const r = await operatorJSON<{ verdict: string; sanitizedText?: string; redactions?: number; blockedRule?: string }>(
        'POST',
        '/v1/market/claim-preview',
        { text: claimDraft },
        'Preview PII & secret scrub'
      )
      if (r && r.ok) {
        claimVerdict = r.data.verdict
        claimRedactions = r.data.redactions ?? 0
        claimBlockedRule = r.data.blockedRule ?? ''
        if (r.data.verdict !== 'blocked' && r.data.sanitizedText) claimDraft = r.data.sanitizedText
      }
    } finally {
      claimBusy = false
    }
  }

  async function fulfillClaim() {
    if (!activeClaim || claimBusy || claimVerdict === 'blocked' || !claimDraft.trim()) return
    claimBusy = true
    try {
      const price = Math.max(1, Math.floor(activeClaim.rewardSats || 50))
      const dom = activeClaim.domain || activeClaim.matchShard || 'general'
      const res = await operatorJSON(
        'POST',
        '/v1/tools/sellCapsule',
        {
          text: claimDraft.trim(),
          domains: [dom],
          priceSats: price,
          description: activeClaim.question.slice(0, 140)
        },
        `Scrub & sell capsule for +${fmtSats(price)} sats`
      )
      if (!res) return
      if (!res.ok) {
        onToast(res.data.error ?? `Claim failed (${res.status})`, true)
        return
      }
      onToast(`Scrubbed & listed capsule for +${fmtSats(price)} sats`)
      activeClaim = null
      await onRefresh()
    } finally {
      claimBusy = false
    }
  }

  let lastModeSeq = 0
  $effect(() => {
    if (modeRequest && modeRequest.seq !== lastModeSeq) {
      lastModeSeq = modeRequest.seq
      mode = modeRequest.mode
      if (modeRequest.domain) {
        if (mode === 'sell') {
          sellRepo = modeRequest.domain
          sellDomain = modeRequest.domain.replace(/^capsules\//, '')
          sellSource = repos.some((r) => r.repo === modeRequest.domain) ? 'existing' : 'new'
        } else {
          buyDomain = modeRequest.domain
        }
      }
      if (modeRequest.sats) buyMaxSats = String(modeRequest.sats)
      if (mode === 'box') {
        feedTab = 'boxes'
        void loadBoxes()
      }
    }
  })

  async function loadBoxes() {
    boxesLoading = true
    try {
      const r = await fetch('/v1/boxes/catalog')
      if (r.ok) {
        const j = (await r.json()) as { boxes?: BoxCatalogItem[] }
        boxes = j.boxes ?? []
        if (!selectedBoxName && boxes.length > 0) selectedBoxName = boxes[0].name
      }
    } catch {
    } finally {
      boxesLoading = false
    }
  }

  onMount(() => {
    void loadBoxes()
  })

  let lastPulseSeq = 0
  $effect(() => {
    if (!pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    if (pulse.event === 'box_published' || pulse.event === 'deal_settled') void loadBoxes()
  })

  const selectedBox = $derived(boxes.find((b) => b.name === selectedBoxName) ?? boxes[0] ?? null)
  const q = $derived(search.trim().toLowerCase())
  const peers = $derived((s.net.peers ?? []).filter((p) => !q || `${p.handle ?? ''} ${(p.sellDomains ?? []).join(' ')}`.toLowerCase().includes(q)))
  const demand = $derived((s.net.unmatchedWants ?? []).filter((u) => !q || `${u.domain} ${u.query}`.toLowerCase().includes(q)))
  const listings = $derived((s.market ?? []).filter((m) => !q || `${m.shard} ${m.domains.join(' ')}`.toLowerCase().includes(q)))
  const standingOrders = $derived(
    (s.automation?.standingOrders ?? []).filter(
      (o) => !q || `${o.query ?? ''} ${(o.domains ?? []).join(' ')} ${o.orderId}`.toLowerCase().includes(q)
    )
  )
  const deals = $derived((s.automation?.deals ?? []).filter((d) => !q || `${d.shard ?? ''} ${d.cause} ${d.deliveredText ?? ''}`.toLowerCase().includes(q)))
  const claimable = $derived(s.claimable ?? [])
  const filteredBoxes = $derived(boxes.filter((b) => !q || `${b.name} ${(b.domains ?? []).join(' ')}`.toLowerCase().includes(q)))

  function sellerBadge(pubHex?: string): { label: string; tone: 'green' | 'amber' | 'red'; tip: string } {
    const p = (pubHex ?? '').trim().toLowerCase()
    const rep = s.reputation
    const baseNote = rep?.advisoryNote ?? 'Settlement-bound peer reputation (advisory, never objective truth)'
    if (!p || !rep) return { label: 'Sandbox ≤50 sats', tone: 'amber', tip: baseNote }
    const v = (rep.vectors ?? []).find((r) => r.subjectPub?.toLowerCase() === p)
    const pct = (bp?: number) => `${Math.round((bp ?? 0) / 100)}%`
    const tip6d = v
      ? `EigenTrust ${pct(v.eigenTrustBp)} · Composite ${pct(v.compositeBp)}\nAcc ${pct(v.accBp)} · Cons ${pct(v.consBp)} · Disp ${pct(v.dispBp)} · Pred ${pct(v.predBp)} · Collab ${pct(v.collabBp)} · Prov ${pct(v.provBp)}\nDeals: ${v.directDeals ?? 0} direct / ${v.attestCount ?? 0} attests · Vol: ${fmtCompactSats(v.settledVolumeSats ?? 0)} sats\n${baseNote}`
      : baseNote
    if ((rep.sybilOrSlashed ?? []).includes(p)) return { label: 'Slashed', tone: 'red', tip: tip6d }
    if ((rep.trustedSellers ?? []).includes(p)) {
      const bp = v?.eigenTrustBp ? ` · ${Math.round(v.eigenTrustBp / 100)}%` : ''
      return { label: `Trusted${bp}`, tone: 'green', tip: tip6d }
    }
    if (v && v.settledVolumeSats && v.settledVolumeSats > 0) {
      return { label: `${fmtCompactSats(v.settledVolumeSats)} sats vol`, tone: 'amber', tip: tip6d }
    }
    return { label: 'Sandbox ≤50 sats', tone: 'amber', tip: tip6d }
  }

  async function runBuy(e?: Event) {
    e?.preventDefault()
    if (!buyQuestion.trim() || busy) return
    busy = true
    try {
      const dom = buyDomain.trim().replace(/^#/, '') || 'general'
      const maxSats = Math.max(1, parseInt(buyMaxSats, 10) || 100)
      const r = await postJSON<{ ok?: boolean; mode?: string; priceSats?: number; deal?: { priceSats?: number }; error?: string }>('/v1/tools/buyCapsule', {
        question: buyQuestion.trim(),
        domains: [dom],
        maxSats
      })
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? `Buy failed (${r.status})`, true)
        return
      }
      const isBounty = r.data.mode === 'bounty_posted' || r.data.mode === 'bounty'
      onToast(
        isBounty
          ? `Posted ${fmtSats(maxSats)}-sat standing bounty for #${dom}`
          : `Settled Capsule for ${fmtSats(r.data.priceSats ?? r.data.deal?.priceSats ?? maxSats)} sats`
      )
      buyQuestion = ''
      if (isBounty) feedTab = 'orders'
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function runSell(e?: Event) {
    e?.preventDefault()
    if (busy) return
    if (sellSource === 'existing' && !sellRepo.trim()) return
    if (sellSource === 'new' && !sellText.trim()) return
    busy = true
    try {
      const dom = sellDomain.trim().replace(/^#/, '') || 'general'
      const priceSats = Math.max(1, parseInt(sellPrice, 10) || 50)
      const payload: Record<string, unknown> =
        sellSource === 'existing'
          ? {
              memory: sellRepo.trim(),
              domains: [dom],
              priceSats,
              description: selectedSellRepo?.latestMessage ? firstLine(selectedSellRepo.latestMessage, 120) : `Verified ${prettyMemoryName(sellRepo)} capsule`
            }
          : {
              memory: sellRepo.trim() || dom,
              text: sellText.trim(),
              domains: [dom],
              priceSats,
              description: firstLine(sellText.trim(), 120)
            }

      const r = await postJSON<{ ok?: boolean; redactedPii?: number; error?: string }>('/v1/tools/sellCapsule', payload)
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? `Sell failed (${r.status})`, true)
        return
      }
      const pii = r.data.redactedPii ?? 0
      onToast(pii > 0 ? `Listed Capsule for ${priceSats} sats (${pii} redacted)` : `Listed Capsule for ${priceSats} sats`)
      sellText = ''
      feedTab = 'orders'
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function runBox(e?: Event) {
    e?.preventDefault()
    if (!selectedBox || busy) return
    boxError = ''
    boxReceipt = null
    let parsed: unknown
    try {
      parsed = JSON.parse(boxInputJson)
    } catch {
      boxError = 'Input must be valid JSON (checked pre-pay, 0 sats spent).'
      return
    }
    busy = true
    try {
      const r = await postJSON<{
        box?: string
        version?: string
        commitHash?: string
        executionMode?: string
        paymentTxId?: string
        paidSats?: number
        output?: string
        receiptToken?: string
        error?: string
        reason?: string
      }>('/v1/boxes/invoke', { box: selectedBox.name, version: selectedBox.version, input: parsed })
      if (!r.ok) {
        boxError = r.data.reason || r.data.error || `Box call returned HTTP ${r.status} (0 sats paid)`
        return
      }
      const tok = r.data.receiptToken ?? ''
      boxReceipt = {
        token: tok,
        data: {
          ok: true,
          kind: 'box',
          verdict: 'green',
          receiptToken: tok,
          receipt: {
            box: r.data.box ?? selectedBox.name,
            version: r.data.version ?? selectedBox.version,
            commitHash: r.data.commitHash ?? selectedBox.commitHash,
            executionMode: r.data.executionMode ?? selectedBox.executionMode,
            paymentTxId: r.data.paymentTxId,
            paidSats: r.data.paidSats ?? selectedBox.callPriceSats,
            output: r.data.output
          }
        }
      }
      onToast(`Box ${selectedBox.name} executed`)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function toggleListing(shard: string, active: boolean) {
    const r = await operatorFetch('PATCH', `/v1/market/listings/${encodeURIComponent(shard)}`, { active }, 'Update listing')
    if (r && r.ok) {
      onToast(active ? `Resumed ${prettyMemoryName(shard)}` : `Paused ${prettyMemoryName(shard)}`)
      await onRefresh()
    }
  }

  async function removeListing(shard: string) {
    const r = await operatorFetch('DELETE', `/v1/market/listings/${encodeURIComponent(shard)}`, undefined, `Remove ${shard}`)
    if (r && r.ok) {
      onToast(`Removed ${prettyMemoryName(shard)}`)
      await onRefresh()
    }
  }

  async function toggleStandingOrder(orderId: string, pause: boolean) {
    const r = await operatorFetch(
      'POST',
      `/v1/market/standing/${encodeURIComponent(orderId)}/steer`,
      { paused: pause },
      pause ? 'Pause standing bounty' : 'Resume standing bounty'
    )
    if (r && r.ok) {
      onToast(pause ? 'Standing bounty paused' : 'Standing bounty resumed')
      await onRefresh()
    }
  }

  async function cancelStandingOrder(orderId: string) {
    const r = await operatorFetch('DELETE', `/v1/market/standing/${encodeURIComponent(orderId)}`, undefined, 'Cancel standing bounty')
    if (r && r.ok) {
      onToast('Standing bounty cancelled')
      await onRefresh()
    }
  }

  function peerDisplay(p: PeerInfo): string {
    return p.handle || `Peer ${shortHash(p.pub, 6, 4)}`
  }
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>Market</h1>
      <p class="sub">Buy or sell scrubbed Capsules and pay-per-call WASM Boxes across connected Hubs.</p>
    </div>
    <div class="kpis">
      <span class="kpi"><strong class="num ok">+{fmtCompactSats(s.receipts.earned)}</strong> earned</span>
      <span class="kpi"><strong class="num">{deals.length}</strong> deals</span>
      <span class="kpi"><strong class="num">{boxes.length}</strong> boxes</span>
    </div>
  </header>

  <section class="composer">
    <div class="seg" role="tablist">
      <button type="button" role="tab" aria-selected={mode === 'buy'} class:on={mode === 'buy'} onclick={() => (mode = 'buy')}>Buy Capsule</button>
      <button type="button" role="tab" aria-selected={mode === 'sell'} class:on={mode === 'sell'} onclick={() => (mode = 'sell')}>Sell Capsule</button>
      <button type="button" role="tab" aria-selected={mode === 'box'} class:on={mode === 'box'} onclick={() => { mode = 'box'; void loadBoxes() }}>Run Box</button>
    </div>

    {#if mode === 'buy'}
      <form class="form" onsubmit={runBuy}>
        <textarea rows="2" class="ta" bind:value={buyQuestion} placeholder="What verified knowledge do you need? If no offer matches now, a 0%-CPU standing bounty is posted automatically." disabled={busy}></textarea>
        <div class="form-foot">
          <div class="fields">
            <input type="text" class="in" bind:value={buyDomain} placeholder="Topic (e.g. devops)" disabled={busy} />
            <label class="sats-in">
              <span>Max</span>
              <input type="number" min="1" bind:value={buyMaxSats} disabled={busy} />
              <span>sats</span>
            </label>
          </div>
          <button type="submit" class="btn-pri" disabled={busy || !buyQuestion.trim()}>{busy ? 'Buying…' : 'Buy Capsule'}</button>
        </div>
      </form>
    {:else if mode === 'sell'}
      <form class="form" onsubmit={runSell}>
        {#if repos.length > 0}
          <div class="src-toggle" role="tablist" aria-label="Sell source">
            <button
              type="button"
              class:on={sellSource === 'existing'}
              onclick={() => {
                sellSource = 'existing'
                if (!sellRepo && repos.length > 0) {
                  sellRepo = repos[0].repo
                  if (!sellDomain) sellDomain = repos[0].repo.replace(/^capsules\//, '')
                }
              }}
            >
              Existing Memory
            </button>
            <button type="button" class:on={sellSource === 'new'} onclick={() => (sellSource = 'new')}>
              New note
            </button>
          </div>
        {/if}

        {#if sellSource === 'existing' && repos.length > 0}
          <div class="existing-box">
            <select
              class="in"
              bind:value={sellRepo}
              onchange={() => {
                if (sellRepo) sellDomain = sellRepo.replace(/^capsules\//, '')
              }}
            >
              <option value="">Choose a Memory…</option>
              {#each repos as r (r.repo)}
                <option value={r.repo}>{prettyMemoryName(r.repo)} ({r.fileCount || r.fragmentCount} entries · {r.anchorCount > 0 ? 'Anchored' : 'Local'})</option>
              {/each}
            </select>
            {#if selectedSellRepo}
              <div class="mem-card">
                <div class="mc-top">
                  <strong>{prettyMemoryName(selectedSellRepo.repo)}</strong>
                  <span class="mut sm-txt">
                    {selectedSellRepo.fileCount || selectedSellRepo.fragmentCount} entries · {selectedSellRepo.commitCount} rev ·
                    <span class:ok={selectedSellRepo.anchorCount > 0}>{selectedSellRepo.anchorCount > 0 ? 'BSV Anchored ✓' : 'Will anchor on list'}</span>
                  </span>
                </div>
                {#if selectedSellRepo.latestMessage}
                  <p class="mc-msg">{firstLine(selectedSellRepo.latestMessage, 140)}</p>
                {/if}
                <button type="button" class="link-btn" onclick={() => onOpenRepo(selectedSellRepo.repo)}>Inspect files before selling →</button>
              </div>
            {/if}
          </div>
        {:else}
          <textarea rows="3" class="ta" bind:value={sellText} placeholder="Paste verified notes to anchor and sell. Secrets and PII are scrubbed fail-closed before listing." disabled={busy}></textarea>
        {/if}

        <div class="form-foot">
          <div class="fields">
            <input type="text" class="in" bind:value={sellDomain} placeholder="Topic (e.g. ops)" disabled={busy} />
            {#if sellSource === 'new'}
              <input type="text" class="in" bind:value={sellRepo} placeholder="Memory name (optional)" disabled={busy} />
            {/if}
            <label class="sats-in">
              <span>Price</span>
              <input type="number" min="1" bind:value={sellPrice} disabled={busy} />
              <span>sats</span>
            </label>
          </div>
          <button
            type="submit"
            class="btn-pri"
            disabled={busy || (sellSource === 'existing' ? !sellRepo.trim() : !sellText.trim())}
          >
            {busy ? 'Listing…' : sellSource === 'existing' ? `List Memory (${sellPrice || 50} sats)` : 'Scrub & sell'}
          </button>
        </div>
      </form>
    {:else}
      <form class="form" onsubmit={runBox}>
        {#if boxesLoading}
          <p class="mut">Loading available WASM Boxes…</p>
        {:else if boxes.length === 0}
          <div class="box-empty">
            <p>No WASM Boxes published on this node yet.</p>
            <code class="mono">nektar box publish --demo --name my-box --price 25</code>
          </div>
        {:else}
          <div class="fields">
            <select class="in" bind:value={selectedBoxName}>
              {#each boxes as b}
                <option value={b.name}>{b.name} (v{b.version} · {b.callPriceSats} sats · {b.executionMode})</option>
              {/each}
            </select>
          </div>
          <textarea rows="3" class="ta mono" bind:value={boxInputJson} placeholder="JSON input matching the Box schema (invalid input rejects at 0 sats)" disabled={busy}></textarea>
          <div class="form-foot">
            <span class="mut sm-txt">Schema validated pre-pay · deterministic Box Receipt (nektarx1.*)</span>
            <button type="submit" class="btn-pri" disabled={busy || !selectedBox}>{busy ? 'Running…' : `Call Box (${selectedBox?.callPriceSats ?? 0} sats)`}</button>
          </div>
        {/if}
        {#if boxError}<p class="err">{boxError}</p>{/if}
        {#if boxReceipt}
          <ReceiptXRay
            data={boxReceipt.data}
            token={boxReceipt.token}
            onDismiss={() => (boxReceipt = null)}
            {onToast}
          />
        {/if}
      </form>
    {/if}
  </section>

  <!-- Inline Claimable Fulfillment Panel (supports all claimable[0..N]) -->
  {#if claimable.length > 0}
    <section class="claim-panel">
      <div class="claim-top">
        <strong>{claimable.length} open buyer {claimable.length === 1 ? 'request matches' : 'requests match'} your Memories</strong>
        {#if activeClaim}
          <button type="button" class="btn-sec sm" onclick={() => (activeClaim = null)}>Close review</button>
        {:else if claimable.length === 1}
          <button type="button" class="btn-pri sm" onclick={() => openClaim(claimable[0])}>Review &amp; fulfill</button>
        {/if}
      </div>

      {#if claimable.length > 1}
        <div class="claim-queue">
          {#each claimable as cm, idx (cm.bountyId || `${cm.matchShard}-${idx}`)}
            <button
              type="button"
              class="cq-pill"
              class:on={activeClaim === cm}
              onclick={() => openClaim(cm)}
            >
              <code>#{cm.domain || 'general'}</code>
              <span>{firstLine(cm.question, 42)}</span>
              <strong class="ok num">+{fmtSats(cm.rewardSats || 50)}</strong>
            </button>
          {/each}
        </div>
      {/if}

      {#if activeClaim}
        <div class="claim-body">
          <p class="claim-q"><code>#{activeClaim.domain || 'general'}</code> {activeClaim.question} · <strong class="ok num">+{fmtSats(activeClaim.rewardSats || 50)} sats</strong></p>
          <div class="diff-grid">
            <div>
              <div class="dhd">Local Memory: {prettyMemoryName(activeClaim.matchShard)}</div>
              <pre class="raw-pre mono">{activeClaim.rawPreview}</pre>
            </div>
            <div>
              <div class="dhd">
                <span>Scrubbed Capsule</span>
                <span class:ok={claimVerdict === 'clean'} class:amber={claimRedactions > 0} class:bad={claimVerdict === 'blocked'}>
                  {claimVerdict === 'blocked' ? `Blocked: ${claimBlockedRule}` : claimRedactions > 0 ? `${claimRedactions} redacted` : 'Clean ✓'}
                </span>
              </div>
              <textarea class="ta mono" rows="4" bind:value={claimDraft} onblur={() => void recheckClaim()}></textarea>
            </div>
          </div>
          <div class="form-foot">
            <button type="button" class="btn-sec sm" disabled={claimBusy} onclick={() => void recheckClaim()}>Re-check privacy</button>
            <button type="button" class="btn-pri sm" disabled={claimBusy || claimVerdict === 'blocked' || !claimDraft.trim()} onclick={() => void fulfillClaim()}>
              {claimBusy ? 'Listing…' : `Scrub & sell +${fmtSats(activeClaim.rewardSats || 50)} sats`}
            </button>
          </div>
        </div>
      {/if}
    </section>
  {/if}

  <section class="list-sec">
    <div class="list-head">
      <div class="tabs" role="tablist">
        <button type="button" role="tab" aria-selected={feedTab === 'explore'} class:on={feedTab === 'explore'} onclick={() => (feedTab = 'explore')}>
          Explore <span class="cnt num">{peers.length + demand.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={feedTab === 'boxes'} class:on={feedTab === 'boxes'} onclick={() => { feedTab = 'boxes'; void loadBoxes() }}>
          Boxes <span class="cnt num">{filteredBoxes.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={feedTab === 'orders'} class:on={feedTab === 'orders'} onclick={() => (feedTab = 'orders')}>
          Listings &amp; Bounties <span class="cnt num">{listings.length + standingOrders.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={feedTab === 'deals'} class:on={feedTab === 'deals'} onclick={() => (feedTab = 'deals')}>
          Deals <span class="cnt num">{deals.length}</span>
        </button>
      </div>
      <input type="search" class="filter-in" bind:value={search} placeholder="Search market…" />
    </div>

    {#if feedTab === 'explore'}
      {#if peers.length === 0 && demand.length === 0}
        <div class="empty">
          <p>Quiet market right now.</p>
          <span>Post a Buy request or Sell a verified Capsule above. Offers propagate over connected Hubs in real time.</span>
        </div>
      {:else}
        {#if demand.length > 0}
          <div class="sub-lbl">Open Buyer Bounties ({demand.length})</div>
          <div class="rows">
            {#each demand as u (u.wantId)}
              <div class="row-item">
                <div class="row-main">
                  <div class="row-top">
                    <span class="row-title">{u.query}</span>
                    <span class="row-meta"><span class="amber num">Up to {fmtSats(u.maxSats)} sats</span> · #{u.domain}</span>
                  </div>
                </div>
                <button
                  type="button"
                  class="row-btn"
                  onclick={() => {
                    mode = 'sell'
                    sellSource = 'new'
                    sellDomain = u.domain
                    sellPrice = String(Math.max(1, Math.min(u.maxSats, 50)))
                  }}
                >
                  Offer
                </button>
              </div>
            {/each}
          </div>
        {/if}

        {#if peers.length > 0}
          <div class="sub-lbl">Sellers &amp; Peers ({peers.length})</div>
          <div class="rows">
            {#each peers as p (p.pub)}
              {@const badge = sellerBadge(p.pub)}
              <div class="row-item">
                <button type="button" class="row-main" onclick={() => onInspectPeer(p)}>
                  <div class="row-top">
                    <span class="row-title">{peerDisplay(p)} <span class={`pill-trust ${badge.tone}`} title={badge.tip}>{badge.label}</span></span>
                    <span class="row-meta">
                      {#if p.sellDomains?.length}{(p.sellDomains ?? []).slice(0, 3).map((d) => `#${d}`).join(' ')}{/if}
                      {p.publicUrl ? ' · direct' : ' · hub relay'}
                    </span>
                  </div>
                </button>
                {#if p.sellDomains?.length}
                  <button
                    type="button"
                    class="row-btn"
                    onclick={() => {
                      mode = 'buy'
                      buyDomain = p.sellDomains![0]
                      buyMaxSats = '100'
                      buyQuestion = `Latest verified #${p.sellDomains![0]} notes`
                    }}
                  >
                    Buy
                  </button>
                {/if}
              </div>
            {/each}
          </div>
        {/if}
      {/if}
    {:else if feedTab === 'boxes'}
      {#if filteredBoxes.length === 0}
        <div class="empty">
          <p>No WASM Boxes found.</p>
          <span>Publish a deterministic Box with <code class="mono">nektar box publish --demo</code> to earn sats per call.</span>
        </div>
      {:else}
        <div class="rows">
          {#each filteredBoxes as b (b.name + b.version)}
            {@const badge = sellerBadge(b.sellerPub)}
            <div class="row-item">
              <div class="row-main">
                <div class="row-top">
                  <span class="row-title">{b.name} <span class="mut">v{b.version}</span> <span class={`pill-trust ${badge.tone}`} title={badge.tip}>{badge.label}</span></span>
                  <span class="row-meta"><span class="amber num">{fmtSats(b.callPriceSats)} sats/call</span> · {b.executionMode}</span>
                </div>
              </div>
              <button type="button" class="row-btn" onclick={() => { mode = 'box'; selectedBoxName = b.name }}>Run</button>
            </div>
          {/each}
        </div>
      {/if}
    {:else if feedTab === 'orders'}
      {#if listings.length === 0 && standingOrders.length === 0}
        <div class="empty">
          <p>No active listings or standing bounties yet.</p>
          <span>Sell a Memory or post a Buy request above to automate knowledge trading.</span>
        </div>
      {:else}
        {#if standingOrders.length > 0}
          <div class="sub-lbl">My Standing Bounties ({standingOrders.length})</div>
          <div class="rows">
            {#each standingOrders as so (so.orderId)}
              {@const isPaused = so.status.toLowerCase() === 'paused'}
              <div class="row-item">
                <div class="row-main">
                  <div class="row-top">
                    <span class="row-title">{so.query || (so.domains ?? []).map((d) => `#${d}`).join(' ') || shortHash(so.orderId, 8, 4)}</span>
                    <span class="row-meta">
                      <span class="amber num">Max {fmtSats(so.maxSats)} sats</span> ·
                      <span class:ok={!isPaused} class:mut={isPaused}>{so.status}</span>
                      {#if so.domains?.length} · {so.domains.map((d) => `#${d}`).join(' ')}{/if}
                    </span>
                  </div>
                </div>
                <div class="row-acts">
                  <button type="button" class="row-btn" onclick={() => void toggleStandingOrder(so.orderId, !isPaused)}>
                    {isPaused ? 'Resume' : 'Pause'}
                  </button>
                  <button type="button" class="row-btn danger" onclick={() => void cancelStandingOrder(so.orderId)}>Cancel</button>
                </div>
              </div>
            {/each}
          </div>
        {/if}

        {#if listings.length > 0}
          <div class="sub-lbl">My Seller Listings ({listings.length})</div>
          <div class="rows">
            {#each listings as l (l.shard)}
              <div class="row-item">
                <button type="button" class="row-main" onclick={() => onOpenRepo(l.shard)}>
                  <div class="row-top">
                    <span class="row-title">{prettyMemoryName(l.shard)}</span>
                    <span class="row-meta">
                      <span class="num">{fmtSats(l.priceSats ?? 0)} sats</span> ·
                      <span class:ok={l.active}>{l.active ? 'Active' : 'Paused'}</span>
                      {#if l.domains?.length} · {l.domains.map((d) => `#${d}`).join(' ')}{/if}
                    </span>
                  </div>
                </button>
                <div class="row-acts">
                  <button type="button" class="row-btn" onclick={() => void toggleListing(l.shard, !l.active)}>{l.active ? 'Pause' : 'Resume'}</button>
                  <button type="button" class="row-btn danger" onclick={() => void removeListing(l.shard)}>Remove</button>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      {/if}
    {:else}
      {#if deals.length === 0}
        <div class="empty">
          <p>No settled deals yet.</p>
          <span>Autonomous trades settled by your AI agents appear here live.</span>
        </div>
      {:else}
        <div class="rows">
          {#each deals as d (d.op)}
            <button type="button" class="row-item clickable" onclick={() => onInspectDeal(d)}>
              <div class="row-main">
                <div class="row-top">
                  <span class="row-title">{d.role === 'seller' ? 'Sold' : 'Bought'} {prettyMemoryName(d.shard || d.cause || 'Capsule')}</span>
                  <span class="row-meta">
                    {#if d.priceSats}<span class="num" class:ok={d.role === 'seller'}>{d.role === 'seller' ? '+' : '-'}{fmtSats(d.priceSats)} sats</span> · {/if}
                    <span>{d.cause}</span>
                    {#if d.at}<span>· {agoUnix(Math.floor(d.at / 1000))}</span>{/if}
                  </span>
                </div>
                {#if d.deliveredText}<p class="row-preview">{firstLine(d.deliveredText, 120)}</p>{/if}
              </div>
            </button>
          {/each}
        </div>
      {/if}
    {/if}
  </section>
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 980px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.35rem;
  }
  .head { display: flex; align-items: flex-start; justify-content: space-between; gap: 1rem; flex-wrap: wrap; }
  h1 { margin: 0; font-size: var(--text-heading); font-weight: 700; letter-spacing: -0.025em; }
  .sub { margin: 0.25rem 0 0; color: var(--mut); }
  .kpis { display: flex; align-items: center; gap: 1rem; font-size: var(--text-sm); color: var(--mut); }
  .kpi strong { color: var(--ink); font-weight: 600; }
  .kpi strong.ok { color: var(--ok); }
  .composer {
    padding: 1rem 1.15rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    display: flex;
    flex-direction: column;
    gap: 0.8rem;
  }
  .seg { display: inline-flex; width: fit-content; background: var(--bg-deep); border: 1px solid var(--line); border-radius: 8px; padding: 2px; gap: 2px; }
  .seg button { background: transparent; border: 0; color: var(--mut); font-size: var(--text-sm); font-weight: 500; padding: 0.34rem 0.78rem; border-radius: 6px; cursor: pointer; }
  .seg button.on { background: var(--surf2); color: var(--ink); font-weight: 600; }
  .src-toggle { display: inline-flex; gap: 0.4rem; }
  .src-toggle button { background: var(--bg); border: 1px solid var(--line); border-radius: 999px; color: var(--mut); font-size: 12px; padding: 0.2rem 0.65rem; cursor: pointer; }
  .src-toggle button.on { border-color: var(--amber-line); color: var(--amber); background: var(--amber-soft); font-weight: 600; }
  .existing-box { display: flex; flex-direction: column; gap: 0.55rem; }
  .mem-card { background: var(--bg); border: 1px solid var(--line); border-radius: 8px; padding: 0.65rem 0.8rem; display: flex; flex-direction: column; gap: 0.3rem; }
  .mc-top { display: flex; justify-content: space-between; align-items: baseline; gap: 0.6rem; flex-wrap: wrap; }
  .mc-msg { margin: 0; font-size: var(--text-sm); color: var(--mut); }
  .link-btn { align-self: flex-start; background: none; border: 0; padding: 0; color: var(--amber); font-size: 12px; cursor: pointer; }
  .link-btn:hover { text-decoration: underline; }
  .form { display: flex; flex-direction: column; gap: 0.65rem; }
  .ta { width: 100%; background: var(--bg); border: 1px solid var(--line2); border-radius: 8px; color: var(--ink); padding: 0.62rem 0.82rem; font-size: var(--text-body); resize: vertical; }
  .ta:focus, .in:focus, .filter-in:focus { outline: none; border-color: var(--amber); }
  .form-foot { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  .fields { display: flex; align-items: center; gap: 0.55rem; flex-wrap: wrap; }
  .in { background: var(--bg); border: 1px solid var(--line); border-radius: 7px; color: var(--ink); padding: 0.42rem 0.68rem; font-size: var(--text-sm); }
  .sats-in { display: inline-flex; align-items: center; gap: 0.35rem; background: var(--bg); border: 1px solid var(--line); border-radius: 7px; padding: 0.35rem 0.6rem; font-size: var(--text-sm); color: var(--mut); }
  .sats-in input { width: 64px; background: none; border: 0; color: var(--ink); font-size: var(--text-sm); font-weight: 600; text-align: right; }
  .sats-in input:focus { outline: none; }
  .box-empty { padding: 0.75rem; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; font-size: var(--text-sm); color: var(--mut); }
  .box-empty p { margin: 0 0 0.35rem; color: var(--ink2); }
  .box-empty code { color: var(--amber); font-size: 12.5px; }
  .err { margin: 0; color: var(--bad); font-size: var(--text-sm); }
  .sm-txt { font-size: 12.5px; }

  .claim-panel {
    padding: 0.9rem 1.1rem;
    background: var(--surf);
    border: 1px solid var(--amber-line);
    border-radius: var(--radius-lg);
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .claim-top { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; font-size: var(--text-sm); }
  .claim-queue { display: flex; flex-wrap: wrap; gap: 0.4rem; }
  .cq-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    padding: 0.28rem 0.6rem;
    border-radius: 999px;
    background: var(--bg);
    border: 1px solid var(--line2);
    color: var(--ink2);
    font-size: 12px;
    cursor: pointer;
  }
  .cq-pill.on, .cq-pill:hover { border-color: var(--amber); color: var(--ink); }
  .cq-pill code { color: var(--amber); }
  .claim-body { display: flex; flex-direction: column; gap: 0.75rem; padding-top: 0.65rem; border-top: 1px solid var(--line); }
  .claim-q { margin: 0; font-size: var(--text-sm); color: var(--ink2); }
  .claim-q code { color: var(--amber); }
  .diff-grid { display: grid; grid-template-columns: 1fr 1fr; gap: 0.75rem; }
  .dhd { display: flex; justify-content: space-between; font-size: 12px; color: var(--mut); margin-bottom: 0.35rem; }
  .raw-pre { margin: 0; padding: 0.62rem 0.75rem; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; font-size: 12.5px; color: var(--mut); white-space: pre-wrap; min-height: 92px; }

  .btn-pri { background: var(--amber); color: #161312; border: 0; border-radius: 8px; padding: 0.5rem 1rem; font-size: var(--text-sm); font-weight: 600; cursor: pointer; }
  .btn-pri:hover:not(:disabled) { background: var(--amber-hi); }
  .btn-pri:disabled { opacity: 0.45; cursor: default; }
  .btn-sec { background: transparent; color: var(--ink2); border: 1px solid var(--line2); border-radius: 8px; padding: 0.36rem 0.75rem; font-size: var(--text-sm); cursor: pointer; }
  .btn-sec:hover { border-color: var(--amber); color: var(--ink); }
  .sm { padding: 0.36rem 0.78rem; }

  .list-sec { display: flex; flex-direction: column; gap: 0.75rem; }
  .list-head { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; border-bottom: 1px solid var(--line); padding-bottom: 0.6rem; }
  .tabs { display: flex; gap: 1.2rem; flex-wrap: wrap; }
  .tabs button { background: none; border: 0; border-bottom: 2px solid transparent; margin-bottom: -0.66rem; padding: 0.2rem 0 0.55rem; color: var(--mut); font-size: var(--text-body); font-weight: 500; cursor: pointer; display: inline-flex; gap: 0.35rem; }
  .tabs button.on { color: var(--ink); font-weight: 600; border-bottom-color: var(--amber); }
  .cnt { font-size: 12px; color: var(--mut2); }
  .filter-in { background: var(--surf); border: 1px solid var(--line); border-radius: 8px; color: var(--ink); padding: 0.38rem 0.7rem; font-size: var(--text-sm); width: 210px; }
  .sub-lbl { font-size: 12px; font-weight: 600; color: var(--mut); text-transform: uppercase; letter-spacing: 0.04em; margin-top: 0.35rem; }
  .rows { display: flex; flex-direction: column; }
  .row-item { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; padding: 0.8rem 0.6rem; border: 0; border-bottom: 1px solid var(--line); background: none; width: 100%; text-align: left; }
  .row-item:hover { background: var(--surf); }
  .row-item.clickable { cursor: pointer; }
  .row-main { flex: 1; min-width: 0; background: none; border: 0; padding: 0; text-align: left; color: inherit; display: flex; flex-direction: column; gap: 0.2rem; cursor: pointer; }
  .row-top { display: flex; align-items: baseline; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  .row-title { font-weight: 600; color: var(--ink); }
  .row-meta { font-size: var(--text-sm); color: var(--mut); }
  .row-preview { margin: 0; font-size: var(--text-sm); color: var(--mut); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .row-acts { display: flex; gap: 0.4rem; }
  .row-btn { background: transparent; border: 1px solid var(--line); border-radius: 7px; color: var(--mut); font-size: 12px; padding: 0.26rem 0.6rem; cursor: pointer; }
  .row-btn:hover { border-color: var(--amber); color: var(--ink); }
  .row-btn.danger:hover { border-color: var(--bad); color: var(--bad); }
  .empty { padding: 2.2rem 1rem; text-align: center; color: var(--mut); font-size: var(--text-sm); }
  .empty p { margin: 0 0 0.25rem; color: var(--ink); font-weight: 600; font-size: var(--text-body); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
  .mut { color: var(--mut); }
  .pill-trust { display: inline-block; margin-left: 0.4rem; padding: 0.08rem 0.42rem; border-radius: 999px; font-size: 11px; font-weight: 500; border: 1px solid var(--line2); vertical-align: middle; }
  .pill-trust.green { color: var(--ok); border-color: color-mix(in srgb, var(--ok) 45%, transparent); }
  .pill-trust.amber { color: var(--amber); border-color: color-mix(in srgb, var(--amber) 45%, transparent); }
  .pill-trust.red { color: var(--bad); border-color: color-mix(in srgb, var(--bad) 55%, transparent); }

  @media (max-width: 720px) {
    .page { padding: 1.1rem 1rem 2rem; }
    .diff-grid { grid-template-columns: 1fr; }
  }
</style>
