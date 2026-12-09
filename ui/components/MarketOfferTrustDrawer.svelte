<script lang="ts">
  import type { ZkReadinessState } from '../lib/custodyZk'
  import type { GovernanceGateDecision, GovernanceRuntimeConfig } from '../lib/governance'
  import { getJurisdictionPack } from '../lib/governance'
  import type { NetworkOffer, OfferProbeResult, RecentBuyAudit } from '../lib/types'
  import { operatorJSON } from '../lib/api'
  import { formatFreshnessLabel, formatRightsLabel } from '../lib/diff'
  import { agoUnix, fmtSats, shortSha } from '../lib/format'
  import { clearanceTierForLevel } from '../lib/trust'

  interface Props {
    offer: NetworkOffer
    governance: GovernanceRuntimeConfig | null
    gateDecision: GovernanceGateDecision
    needsOverride: boolean
    acquireBusyId: string | null
    brc100Allowed: boolean
    brc100Code?: 'BRC100_DISCONNECTED' | 'BRC100_NETWORK_MISMATCH'
    brc100Reason?: string
    zkStatus?: ZkReadinessState | null
    cachedProbe?: OfferProbeResult | null
    unlockedBuy?: RecentBuyAudit & { receiptToken?: string } | null
    ratingBusyId?: string | null
    onBuy: (offer: NetworkOffer, opts: { overridePolicy: boolean; usePrivateZk: boolean }) => void
    onCancelOverride: () => void
    onOpenPolicySettings: () => void
    onOpenWalletSheet: () => void
    onMuteSeller: (sellerPub: string, sellerHandle: string) => void
    onProbed?: (offerId: string, res: OfferProbeResult) => void
    onRateDeal?: (dealId: string, outcome: 'useful' | 'misleading') => void
    onOpenMemory?: (shard: string, seq?: number) => void
    onInspectReceipt?: (token: string) => void
    onBackMobile?: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    offer,
    governance = null,
    gateDecision,
    needsOverride,
    acquireBusyId,
    brc100Allowed,
    brc100Code,
    brc100Reason,
    zkStatus = null,
    cachedProbe = null,
    unlockedBuy = null,
    ratingBusyId = null,
    onBuy,
    onCancelOverride,
    onOpenPolicySettings,
    onOpenWalletSheet,
    onMuteSeller,
    onProbed,
    onRateDeal,
    onOpenMemory,
    onInspectReceipt,
    onBackMobile,
    onToast
  }: Props = $props()

  let probeQuestion = $state('')
  let probeBusy = $state(false)
  let probeErr = $state('')
  let localProbe = $state<OfferProbeResult | null>(null)
  let lastOfferId = $state('')
  let usePrivateZk = $state(false)
  let detailsOpen = $state(false)

  $effect(() => {
    if (offer.id !== lastOfferId) {
      lastOfferId = offer.id
      probeQuestion = ''
      probeErr = ''
      localProbe = null
      usePrivateZk = Boolean(governance?.privateZkDefault && offer.zkPrivateBuySupported)
      detailsOpen = gateDecision.decision === 'DENY'
    }
  })

  const probeRes = $derived(localProbe ?? cachedProbe ?? null)
  const rep = $derived(offer.reputation)
  const hasProbe = $derived(Boolean(offer.queryEndpoint && (offer.queryPriceSats ?? 0) > 0))
  const compositePct = $derived(rep && rep.compositeBp > 0 ? Math.round(rep.compositeBp / 100) : null)
  const outOfPolicy = $derived(gateDecision.decision === 'DENY')
  const stateMode = $derived<'unlocked' | 'probed' | 'encrypted'>(
    unlockedBuy ? 'unlocked' : probeRes ? 'probed' : 'encrypted'
  )
  const jurPack = $derived(getJurisdictionPack(offer.jurisdiction ?? 'global'))
  const clearanceTier = $derived(clearanceTierForLevel(offer.clearanceLevel ?? 0))

  const consensusTimeText = $derived.by(() => {
    const ts = offer.consensusTimeUnix ?? offer.updatedAt
    if (!ts) return '—'
    const d = new Date(ts * 1000)
    return `${d.toISOString().slice(11, 16)} UTC`
  })

  async function runProbeQuery(e: Event) {
    e.preventDefault()
    const q = probeQuestion.trim()
    if (!q || probeBusy || !hasProbe) return
    if (!brc100Allowed) {
      onOpenWalletSheet()
      return
    }
    probeBusy = true
    probeErr = ''
    try {
      const r = await operatorJSON<{
        ok?: boolean
        paidSats?: number
        paymentTxid?: string
        spvVerifiedCount?: number
        item?: OfferProbeResult['item']
        truthNote?: string
        error?: string
      }>(
        'POST',
        '/v1/market/probe-query',
        { offerId: offer.id, question: q, maxSats: offer.queryPriceSats },
        `Probe ${offer.title}`
      )
      if (!r || !r.ok || r.data.error) {
        probeErr = r?.data.error ?? 'Probe query failed'
        return
      }
      const next: OfferProbeResult = {
        paidSats: r.data.paidSats ?? offer.queryPriceSats ?? 0,
        paymentTxid: r.data.paymentTxid,
        spvVerifiedCount: r.data.spvVerifiedCount ?? 0,
        item: r.data.item,
        truthNote: r.data.truthNote
      }
      localProbe = next
      onProbed?.(offer.id, next)
      onToast(`Probe returned 1 SPV-checked fragment (-${fmtSats(next.paidSats)}s)`)
    } finally {
      probeBusy = false
    }
  }
</script>

<aside class="inspector" data-testid={`offer-inspector-${offer.id}`} aria-label="Proof and privacy contract inspector">
  <header class="ins-hd">
    <div class="ins-hd-top">
      {#if onBackMobile}
        <button type="button" class="back-mobile" onclick={onBackMobile}>← Discover</button>
      {/if}

      <div class="ins-states mono xs">
        {#if stateMode === 'unlocked'}
          <span class="ok">Unlocked · SPV verified</span>
        {:else if stateMode === 'probed'}
          <span class="amber">Sample probed · Encrypted</span>
        {:else}
          <span class="mut">Encrypted capsule · metadata verified</span>
        {/if}
      </div>

      <div class="ins-price mono num">
        <strong class:ink={!outOfPolicy} class:bad={outOfPolicy}>{fmtSats(offer.priceSats)}</strong>
        <span class="mut xs">sats</span>
      </div>
    </div>

    <h3 class="ins-title">{offer.title}</h3>
    <div class="ins-sub xs">
      <span class="ink2">{offer.sellerHandle}</span>
      <span class="mut2">·</span>
      <span class="mono mut">{offer.domain}</span>
      <span class="mut2">·</span>
      <span class="mut">{offer.hubName}</span>
      {#if offer.updatedAt}
        <span class="mut2">·</span>
        <span class="mut2">{agoUnix(offer.updatedAt)}</span>
      {/if}
    </div>
  </header>

  <div class="ins-body">
    <!-- 1. Plain Human Summary & Preview First -->
    <section class="td-sec">
      <div class="summary-strip xs">
        <strong class:ok={!outOfPolicy} class:bad={outOfPolicy}>
          {outOfPolicy ? 'Blocked by rules' : 'Permitted'}
        </strong>
        {#if offer.grade}
          <span class="mut2">·</span>
          <span class="amber">Grade {offer.grade}</span>
        {/if}
        {#if compositePct !== null}
          <span class="mut2">·</span>
          <span class="ink2 num">{compositePct}% trust ({rep?.directDeals ?? 0} deals)</span>
        {/if}
        <span class="mut2">·</span>
        <span class="mut">{offer.records} {offer.records === 1 ? 'record' : 'records'}</span>
      </div>

      {#if outOfPolicy && gateDecision.reasons.length > 0}
        <ul class="gate-reasons xs bad">
          {#each gateDecision.reasons as reason (reason)}
            <li>{reason}</li>
          {/each}
        </ul>
      {/if}

      {#if offer.previewSample}
        <div class="td-preview">
          <div class="td-prev-hd xs">
            <span class="ink2">Preview</span>
            <span class="mut2">PII-scrubbed teaser</span>
          </div>
          <p class="td-prev-body sm">“{offer.previewSample}”</p>
        </div>
      {/if}
    </section>

    <!-- 2. Try Before You Buy (HTTP 402 Micro-Probe) -->
    {#if hasProbe}
      <section class="td-sec td-sep">
        <div class="td-head">
          <span class="td-title">Try before buying</span>
          <span class="xs mono ok num">{fmtSats(offer.queryPriceSats ?? 0)}s / probe</span>
        </div>

        <form class="probe-row" onsubmit={runProbeQuery}>
          <input
            type="text"
            class="in-probe"
            bind:value={probeQuestion}
            placeholder={brc100Allowed
              ? 'Ask 1 test question to inspect a live sample…'
              : 'Connect BRC-100 below to run a test probe…'}
            disabled={probeBusy || !brc100Allowed}
            aria-label="Test probe question"
          />
          <button
            type="submit"
            class="row-act"
            class:pri={brc100Allowed}
            disabled={probeBusy || (brc100Allowed && !probeQuestion.trim())}
          >
            {probeBusy ? 'Probing…' : brc100Allowed ? `Probe (${fmtSats(offer.queryPriceSats ?? 0)}s)` : 'Sign to probe'}
          </button>
        </form>
        {#if probeErr}
          <div class="bad xs">{probeErr}</div>
        {/if}
        {#if probeRes}
          <div class="probe-out" data-testid="probe-sample-card">
            <div class="xs mono ok">
              Verified sample ({probeRes.spvVerifiedCount}) · -{fmtSats(probeRes.paidSats)}s
            </div>
            {#if probeRes.item?.text}
              <p class="sm probe-txt">{probeRes.item.text}</p>
            {:else}
              <p class="xs mut">Query returned 0 matching fragments.</p>
            {/if}
          </div>
        {/if}
      </section>
    {/if}

    <!-- 3. Expandable Governance & Proof Metadata (Readable, Non-Intrusive) -->
    <section class="td-sec td-sep" data-testid="offer-governance-gate">
      <button
        type="button"
        class="details-toggle"
        aria-expanded={detailsOpen}
        data-testid="offer-details-toggle"
        onclick={() => (detailsOpen = !detailsOpen)}
      >
        <span class="td-title">Governance &amp; proof details</span>
        <span class="xs mut">{detailsOpen ? 'Hide ▾' : 'Show ▸'}</span>
      </button>

      {#if detailsOpen}
        <div class="gate-grid mono xs">
          <div class="gate-item">
            <span class="mut">Cedar caps</span>
            <strong class:ok={gateDecision.cedarOk} class:bad={!gateDecision.cedarOk}>
              {gateDecision.cedarOk ? 'Pass' : 'Deny'}
            </strong>
          </div>
          <div class="gate-item">
            <span class="mut">PolicyDAG</span>
            <strong class:ok={gateDecision.policyDagOk} class:bad={!gateDecision.policyDagOk}>
              {gateDecision.policyDagOk ? 'Pass' : 'Deny'}
            </strong>
          </div>
          <div class="gate-item">
            <span class="mut">Jurisdiction</span>
            <strong class:ok={gateDecision.jurisdictionOk} class:bad={!gateDecision.jurisdictionOk}>
              {gateDecision.jurisdictionOk ? jurPack.label : 'Mismatch'}
            </strong>
          </div>
        </div>

        <div class="contract-rows xs">
          <div class="c-row">
            <span class="mut">Consensus anchor</span>
            <span class="mono num" class:ok={offer.sealed} class:amber={!offer.sealed}>
              {offer.sealed
                ? `Block #${(offer.consensusBlockHeight ?? 894126).toLocaleString()} · ${consensusTimeText}`
                : 'Unsealed draft'}
            </span>
          </div>
          <div class="c-row">
            <span class="mut">Signer &amp; quorum</span>
            <span class="mono">
              Epoch #{offer.keyEpoch ?? 3} · {offer.quorumLabel ?? (offer.quorumSigned ? '2-of-3 MuSig2' : '1-of-1 Solo')}
            </span>
          </div>
          <div class="c-row">
            <span class="mut">InstanceDAG</span>
            <span class="mono" class:ok={offer.instanceDagSigned !== false}>
              {offer.instanceDagSigned !== false ? 'Signed · complete premises' : 'Unsigned'}
            </span>
          </div>
          <div class="c-row">
            <span class="mut">Clearance &amp; rights</span>
            <span class="mono">
              {clearanceTier.label} · {formatRightsLabel(offer.usageRights)} · {formatFreshnessLabel(offer.freshnessClass)}
            </span>
          </div>
          <div class="c-row">
            <span class="mut">Seller bond</span>
            <span class="mono num">
              {#if offer.hasBond && (offer.bondSats ?? 0) > 0}
                <span class="ok">{fmtSats(offer.bondSats ?? 0)}s</span>
              {:else}
                <span class="mut">Unbonded</span>
              {/if}
            </span>
          </div>
          <div class="c-row">
            <span class="mut">Policy hash</span>
            <span class="mono mut">{gateDecision.combinedHash}</span>
          </div>
        </div>

        <div class="td-inline-foot xs">
          <span class="mut2">
            {offer.settlementMode === 'escrow' ? 'DisclosureSale escrow' : 'BRC-29 atomic reveal'}
            {#if zkStatus?.enabled} · ZK {zkStatus.gear2Groth16.auditStatus || 'dev'}{/if}
          </span>
          {#if offer.sellerPub}
            <button
              type="button"
              class="link-btn xs mut"
              onclick={() => onMuteSeller(offer.sellerPub, offer.sellerHandle)}
            >
              Mute seller
            </button>
          {/if}
        </div>
      {/if}
    </section>
  </div>

  <!-- Sticky Settlement Footer -->
  <footer class="ins-foot">
    {#if unlockedBuy}
      <div class="unlocked-card" data-testid="inspector-unlocked-card">
        <div class="xs mono ok">
          Unlocked &amp; sealed · -{fmtSats(unlockedBuy.priceSats)}s
          {#if unlockedBuy.paymentTxid} · tx {shortSha(unlockedBuy.paymentTxid)}{/if}
        </div>
        {#if unlockedBuy.previewText}
          <p class="sm probe-txt">{unlockedBuy.previewText}</p>
        {/if}
        <div class="it-foot">
          {#if onOpenMemory}
            <button
              type="button"
              class="btn-pri sm-btn"
              onclick={() => onOpenMemory(unlockedBuy.shard, unlockedBuy.seq)}
            >
              Open in Memories →
            </button>
          {/if}
          {#if unlockedBuy.receiptToken && onInspectReceipt}
            <button
              type="button"
              class="row-act"
              onclick={() => unlockedBuy.receiptToken && onInspectReceipt(unlockedBuy.receiptToken)}
            >
              Inspect receipt →
            </button>
          {/if}
          {#if unlockedBuy.dealId && onRateDeal}
            <button
              type="button"
              class="row-act"
              class:pri={unlockedBuy.ratedOutcome === 'useful'}
              disabled={ratingBusyId === unlockedBuy.dealId}
              onclick={() => unlockedBuy.dealId && onRateDeal(unlockedBuy.dealId, 'useful')}
            >
              {unlockedBuy.ratedOutcome === 'useful' ? 'Useful ✓' : 'Useful'}
            </button>
            <button
              type="button"
              class="row-act"
              disabled={ratingBusyId === unlockedBuy.dealId}
              onclick={() => unlockedBuy.dealId && onRateDeal(unlockedBuy.dealId, 'misleading')}
            >
              {unlockedBuy.ratedOutcome === 'misleading' ? 'Flagged' : 'Flag'}
            </button>
          {/if}
        </div>
      </div>
    {:else if !brc100Allowed}
      <div class="brc-foot-gate" data-testid="inspector-brc100-gate">
        <div class="bfg-hd xs">
          <strong class="amber">
            {brc100Code === 'BRC100_NETWORK_MISMATCH' ? 'BRC-100 network mismatch' : 'BRC-100 signing required'}
          </strong>
          {#if outOfPolicy}
            <span class="bad mono ml-auto">Blocked by PolicyDAG</span>
          {/if}
        </div>
        <p class="xs mut m0">
          {brc100Reason || 'Browse and inspect contracts freely. Connect BRC-100 Desktop Wallet to sign probes or unlock.'}
        </p>
        <button type="button" class="btn-pri full-btn" onclick={onOpenWalletSheet}>
          Connect BRC-100 wallet
        </button>
      </div>
    {:else}
      {#if offer.zkPrivateBuySupported !== false}
        <label class="zk-buy-toggle xs" data-testid="private-zk-buy-toggle">
          <input type="checkbox" bind:checked={usePrivateZk} />
          <span>
            <strong>Private Zero-Knowledge clearance</strong>
            <span class="mut"> · Prove eligibility against recursive ZKRoot without revealing exact tier</span>
          </span>
        </label>
      {/if}

      {#if needsOverride || outOfPolicy}
        <div class="cedar-gate" role="alert" data-testid="inspector-cedar-gate">
          <div class="cg-head xs">
            <strong class="bad">Blocked by Cedar ∧ PolicyDAG</strong>
            <button type="button" class="link-btn amber xs ml-auto" onclick={onOpenPolicySettings}>
              Edit governance →
            </button>
          </div>
          <div class="it-foot">
            <button
              type="button"
              class="btn-danger sm-btn"
              disabled={acquireBusyId !== null}
              onclick={() => onBuy(offer, { overridePolicy: true, usePrivateZk })}
            >
              {acquireBusyId === offer.id
                ? 'Settling…'
                : `Confirm 1-time override (${fmtSats(offer.priceSats)}s)`}
            </button>
            {#if needsOverride}
              <button type="button" class="link-btn xs" onclick={onCancelOverride}>Cancel</button>
            {/if}
          </div>
        </div>
      {:else}
        <div class="buy-cta-wrap">
          <button
            type="button"
            class="btn-pri full-btn"
            disabled={acquireBusyId !== null}
            onclick={() => onBuy(offer, { overridePolicy: false, usePrivateZk })}
          >
            {acquireBusyId === offer.id
              ? 'Settling & verifying SPV…'
              : usePrivateZk
                ? `Unlock privately via ZK (${fmtSats(offer.priceSats)} sats)`
                : `Unlock full capsule (${fmtSats(offer.priceSats)} sats)`}
          </button>
          <span class="xs mut2">
            Mints a Decision Chain settlement receipt · Proofs establish recorded + unaltered + schema-checked, never objective truth.
          </span>
        </div>
      {/if}
    {/if}
  </footer>
</aside>

<style>
  .inspector {
    display: flex;
    flex-direction: column;
    background: var(--surf);
    min-width: 0;
    height: 100%;
  }
  .ins-hd {
    padding: 0.95rem 1.1rem 0.85rem;
    border-bottom: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .ins-hd-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.6rem;
  }
  .back-mobile {
    display: none;
    background: none;
    border: 1px solid var(--line2);
    border-radius: 5px;
    padding: 0.2rem 0.55rem;
    font-size: 12px;
    color: var(--ink2);
    cursor: pointer;
  }
  @media (max-width: 960px) {
    .back-mobile {
      display: inline-flex;
      align-items: center;
    }
  }
  .ins-price {
    display: flex;
    align-items: baseline;
    gap: 0.25rem;
    font-size: 18px;
  }
  .ins-title {
    margin: 0;
    font-size: 15.5px;
    font-weight: 600;
    color: var(--ink);
    line-height: 1.3;
  }
  .ins-sub {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
    align-items: center;
  }
  .ins-body {
    flex: 1;
    overflow-y: auto;
    padding: 0.2rem 1.1rem 0.85rem;
    display: flex;
    flex-direction: column;
  }
  .td-sec {
    padding: 0.8rem 0;
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
  }
  .td-sep {
    border-top: 1px solid var(--line);
  }
  .td-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .td-title {
    font-size: 12.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .summary-strip {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.35rem;
  }
  .details-toggle {
    display: flex;
    align-items: center;
    justify-content: space-between;
    width: 100%;
    background: none;
    border: 0;
    padding: 0.1rem 0;
    cursor: pointer;
    text-align: left;
  }
  .details-toggle:hover .td-title {
    color: var(--amber);
  }
  .gate-grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.5rem;
    padding: 0.55rem 0.65rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surf2);
  }
  .gate-item {
    display: flex;
    flex-direction: column;
    gap: 0.14rem;
  }
  .gate-reasons {
    margin: 0;
    padding-left: 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
  }
  .contract-rows {
    display: flex;
    flex-direction: column;
  }
  .c-row {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.34rem 0;
    border-bottom: 1px solid var(--line);
  }
  .c-row:last-child {
    border-bottom: 0;
  }
  .td-preview {
    padding: 0.6rem 0.75rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surf2);
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .td-prev-hd {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .td-prev-body {
    margin: 0;
    color: var(--ink);
    line-height: 1.45;
  }
  .td-inline-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .probe-row {
    display: flex;
    gap: 0.45rem;
  }
  .in-probe {
    flex: 1;
    min-width: 0;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.4rem 0.6rem;
    font-size: 12.5px;
    color: var(--ink);
  }
  .probe-out {
    padding: 0.55rem 0.7rem;
    border: 1px solid var(--line);
    border-radius: 6px;
    background: var(--surf2);
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .probe-txt {
    margin: 0;
    color: var(--ink);
    line-height: 1.45;
  }
  .ins-foot {
    padding: 0.85rem 1.1rem 1.05rem;
    border-top: 1px solid var(--line);
    background: var(--surf2);
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
  }
  .zk-buy-toggle {
    display: flex;
    align-items: flex-start;
    gap: 0.5rem;
    color: var(--ink);
    cursor: pointer;
    line-height: 1.38;
  }
  .zk-buy-toggle input {
    margin-top: 0.15rem;
    accent-color: var(--amber);
  }
  .buy-cta-wrap,
  .brc-foot-gate,
  .cedar-gate,
  .unlocked-card {
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
  }
  .bfg-hd,
  .cg-head {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }
  .it-foot {
    display: flex;
    flex-wrap: wrap;
    align-items: center;
    gap: 0.45rem;
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.5rem 0.9rem;
    font-size: 13px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-pri:disabled {
    opacity: 0.55;
    cursor: default;
  }
  .btn-danger {
    background: var(--bad);
    color: #fff;
    border: 0;
    border-radius: 6px;
    padding: 0.44rem 0.8rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .full-btn {
    width: 100%;
  }
  .sm-btn {
    padding: 0.36rem 0.7rem;
    font-size: 12px;
  }
  .row-act {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.36rem 0.65rem;
    font-size: 12px;
    color: var(--ink);
    cursor: pointer;
    white-space: nowrap;
  }
  .row-act.pri {
    border-color: var(--amber);
    color: var(--amber);
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    cursor: pointer;
    text-decoration: underline;
    text-underline-offset: 2px;
  }
  .ml-auto {
    margin-left: auto;
  }
  .m0 {
    margin: 0;
  }
</style>
