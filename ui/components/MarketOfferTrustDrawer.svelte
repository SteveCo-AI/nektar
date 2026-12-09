<script lang="ts">
  import type { ZkReadinessState } from '../lib/custodyZk'
  import type { CedarDecision, NetworkOffer, OfferProbeResult, RecentBuyAudit } from '../lib/types'
  import { operatorJSON } from '../lib/api'
  import { formatFreshnessLabel, formatRightsLabel } from '../lib/diff'
  import { agoUnix, fmtSats, shortHash, shortSha } from '../lib/format'

  interface Props {
    offer: NetworkOffer
    needsOverride: boolean
    outOfPolicy: boolean
    activeDecision: CedarDecision | null
    acquireBusyId: string | null
    brc100Allowed: boolean
    brc100Code?: 'BRC100_DISCONNECTED' | 'BRC100_NETWORK_MISMATCH'
    brc100Reason?: string
    zkStatus?: ZkReadinessState | null
    cachedProbe?: OfferProbeResult | null
    unlockedBuy?: RecentBuyAudit | null
    ratingBusyId?: string | null
    onBuy: (offer: NetworkOffer, overridePolicy: boolean) => void
    onCancelOverride: () => void
    onOpenPolicySettings: () => void
    onOpenWalletSheet: () => void
    onMuteSeller: (sellerPub: string, sellerHandle: string) => void
    onProbed?: (offerId: string, res: OfferProbeResult) => void
    onRateDeal?: (dealId: string, outcome: 'useful' | 'misleading') => void
    onOpenMemory?: (shard: string, seq?: number) => void
    onBackMobile?: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    offer,
    needsOverride,
    outOfPolicy,
    activeDecision,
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
    onBackMobile,
    onToast
  }: Props = $props()

  let probeQuestion = $state('')
  let probeBusy = $state(false)
  let probeErr = $state('')
  let localProbe = $state<OfferProbeResult | null>(null)
  let lastOfferId = $state('')

  $effect(() => {
    if (offer.id !== lastOfferId) {
      lastOfferId = offer.id
      probeQuestion = ''
      probeErr = ''
      localProbe = null
    }
  })

  const probeRes = $derived(localProbe ?? cachedProbe ?? null)
  const rep = $derived(offer.reputation)
  const hasProbe = $derived(Boolean(offer.queryEndpoint && (offer.queryPriceSats ?? 0) > 0))
  const compositePct = $derived(rep && rep.compositeBp > 0 ? Math.round(rep.compositeBp / 100) : null)
  const accPct = $derived(rep && rep.accBp > 0 ? Math.round(rep.accBp / 100) : null)
  const dispPct = $derived(rep && rep.dispBp > 0 ? Math.round(rep.dispBp / 100) : null)
  const predPct = $derived(rep && rep.predBp > 0 ? Math.round(rep.predBp / 100) : null)
  const stateMode = $derived<'unlocked' | 'probed' | 'encrypted'>(
    unlockedBuy ? 'unlocked' : probeRes ? 'probed' : 'encrypted'
  )

  const settlementAudit = $derived.by<{ label: string; tone: 'ok' | 'amber' | 'mut' }>(() => {
    const isEscrow = offer.settlementMode === 'escrow'
    if (!zkStatus) {
      return isEscrow
        ? { label: 'Experimental ZK · status unavailable', tone: 'amber' }
        : { label: 'SPV hash-reveal', tone: 'mut' }
    }
    if (!zkStatus.enabled) {
      return isEscrow
        ? { label: 'Experimental ZK · disabled', tone: 'amber' }
        : { label: 'SPV hash-reveal', tone: 'mut' }
    }
    const g2 = zkStatus.gear2Groth16
    const g1 = zkStatus.gear1Plonk
    if (zkStatus.externalAuditCompleted && g2.auditStatus === 'audited') {
      return { label: `Experimental ZK audited (${g2.vkMode})`, tone: 'ok' }
    }
    if (isEscrow) {
      const modeTag = g2.vkMode === 'dev' ? 'dev keys' : 'pre-audit'
      return { label: `Experimental ZK ${g2.auditStatus || 'unaudited'} (${modeTag})`, tone: 'amber' }
    }
    return {
      label: `SPV hash-reveal · Experimental ZK ${g1.auditStatus || 'unaudited'}`,
      tone: 'mut'
    }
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
        `Probe query (${offer.queryPriceSats}s)`
      )
      if (!r) return
      if (!r.ok || !r.data.ok) {
        probeErr = r.data.error ?? 'Probe query failed'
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

<aside class="inspector" data-testid={`offer-inspector-${offer.id}`} aria-label="Encrypted capsule inspector">
  <!-- Header: State + Title + Price -->
  <header class="ins-hd">
    <div class="ins-hd-top">
      {#if onBackMobile}
        <button type="button" class="back-mobile" onclick={onBackMobile}>← Offers</button>
      {/if}

      <div class="ins-states mono xs">
        {#if stateMode === 'unlocked'}
          <span class="state-badge unlocked">
            <svg viewBox="0 0 16 16" width="11" height="11" aria-hidden="true">
              <rect x="3" y="7" width="10" height="7" rx="1.6" fill="none" stroke="currentColor" stroke-width="1.5" />
              <path d="M5.5 7V5a2.5 2.5 0 0 1 4.7-1.2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
            </svg>
            UNLOCKED · SPV ✓
          </span>
        {:else if stateMode === 'probed'}
          <span class="state-badge probed">
            <svg viewBox="0 0 16 16" width="11" height="11" aria-hidden="true">
              <circle cx="7" cy="7" r="4.5" fill="none" stroke="currentColor" stroke-width="1.5" />
              <path d="M10.5 10.5L14 14" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
            </svg>
            PROBED
          </span>
        {:else}
          <span class="state-plain amber">
            <svg viewBox="0 0 16 16" width="11" height="11" aria-hidden="true">
              <rect x="3" y="7" width="10" height="7" rx="1.6" fill="none" stroke="currentColor" stroke-width="1.5" />
              <path d="M5.5 7V5a2.5 2.5 0 0 1 5 0v2" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" />
            </svg>
            Encrypted · metadata only
          </span>
        {/if}

        {#if outOfPolicy && stateMode !== 'unlocked'}
          <span class="state-badge deny">CEDAR DENY</span>
        {/if}
      </div>

      <div class="ins-price mono num">
        <strong class:amber={!outOfPolicy} class:bad={outOfPolicy}>{fmtSats(offer.priceSats)}</strong>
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
    <!-- Block 1: Verifiable Metadata (unboxed tabular strip) + Safe Seller Preview -->
    <section class="td-sec">
      <div class="td-head">
        <span class="td-kicker mono">1. SEALED SPEC · VERIFIED METADATA</span>
      </div>

      <div class="spec-strip mono num xs">
        {#if offer.grade}
          <strong class="amber" title="NMU-1 provable commodity tier">Grade {offer.grade}</strong>
          <span class="mut2">·</span>
        {/if}
        <span>{offer.records} {offer.records === 1 ? 'rec' : 'recs'}</span>
        {#if offer.unitCount}
          <span class="mut2">·</span>
          <span>{offer.unitCount.toLocaleString()} units</span>
        {/if}
        {#if offer.satsPer1kUnits}
          <span class="mut2">·</span>
          <span>{fmtSats(offer.satsPer1kUnits)}s/1k</span>
        {/if}
        {#if offer.freshnessClass}
          <span class="mut2">·</span>
          <span class="mut">{formatFreshnessLabel(offer.freshnessClass)}</span>
        {/if}
        {#if offer.usageRights}
          <span class="mut2">·</span>
          <span class="mut">{formatRightsLabel(offer.usageRights)}</span>
        {/if}
        <span class="mut2">·</span>
        <span class:ok={offer.sealed} class:amber={!offer.sealed}>
          {offer.sealed ? 'Merkle sealed ✓' : 'Unsealed draft'}
        </span>
      </div>

      {#if offer.summary && offer.summary !== offer.title}
        <p class="td-sum sm">{offer.summary}</p>
      {/if}

      {#if offer.previewSample}
        <div class="td-preview">
          <div class="td-prev-hd xs mono">
            <span class="ink2">Safe seller preview</span>
            <span class="mut2">Seller-declared · PII-scrubbed · not plaintext proof</span>
          </div>
          <p class="td-prev-body sm">“{offer.previewSample}”</p>
        </div>
      {:else}
        <div class="td-preview empty-prev xs mut">
          No seller teaser provided — evaluate via track record, bond, or HTTP 402 probe below.
        </div>
      {/if}

      {#if offer.ontologyId}
        <div class="xs mono mut">
          Ontology <span class="ink2">{shortHash(offer.ontologyId, 10, 6)}</span>
          {#if offer.subjectVersion} · Pin <span class="ink2">{offer.subjectVersion}</span>{/if}
        </div>
      {/if}
    </section>

    <!-- Block 2: Verifiable Seller Track Record & Economic Safety -->
    <section class="td-sec td-sep">
      <div class="td-head">
        <span class="td-kicker mono">2. SELLER TRACK RECORD &amp; SAFETY</span>
        {#if offer.sellerPub}
          <button
            type="button"
            class="link-btn xs mut"
            onclick={() => onMuteSeller(offer.sellerPub, offer.sellerHandle)}
            title="Hide offers from this seller locally"
          >
            Mute seller
          </button>
        {/if}
      </div>

      <div class="td-metrics mono xs">
        <div class="td-m">
          <span class="mut">Trust tier</span>
          <strong
            class:ok={rep?.trustTier === 'trusted'}
            class:amber={!rep || rep.trustTier === 'sandbox'}
            class:bad={rep?.trustTier === 'blocked'}
          >
            {rep?.trustTier === 'trusted'
              ? 'Trusted'
              : rep?.trustTier === 'blocked'
                ? 'Blocked / Slashed'
                : 'Newcomer sandbox'}
          </strong>
        </div>
        <div class="td-m">
          <span class="mut">Settled deals</span>
          <strong>
            {rep?.directDeals ?? 0} deals
            {#if (rep?.settledVolumeSats ?? 0) > 0}
              <span class="mut">· {fmtSats(rep?.settledVolumeSats ?? 0)}s</span>
            {/if}
            {#if (rep?.faultCount ?? 0) > 0}
              <span class="bad">· {rep?.faultCount} fault</span>
            {/if}
          </strong>
        </div>
        <div class="td-m">
          <span class="mut">Collateral bond</span>
          <strong>
            {#if offer.hasBond && (offer.bondSats ?? 0) > 0}
              <span class="ok">Bonded ({fmtSats(offer.bondSats ?? 0)}s · SPV ✓)</span>
            {:else if (offer.declaredBondSats ?? 0) > 0}
              <span class="mut">Unverified claim ({fmtSats(offer.declaredBondSats ?? 0)}s · ignored by Cedar)</span>
            {:else}
              <span class="mut">Unbonded</span>
            {/if}
          </strong>
        </div>
        <div class="td-m">
          <span class="mut">Settlement &amp; audit</span>
          <strong>
            <span class="ink2">{offer.settlementMode === 'escrow' ? 'DisclosureSale Escrow' : 'BRC-29 Atomic'}</span>
            <span
              class="audit-qual"
              class:ok={settlementAudit.tone === 'ok'}
              class:amber={settlementAudit.tone === 'amber'}
              class:mut={settlementAudit.tone === 'mut'}
            >
              · {settlementAudit.label}
            </span>
          </strong>
        </div>
      </div>

      {#if compositePct !== null}
        <div class="rep-bars">
          <div class="rep-top xs mono">
            <span class="mut">6D EigenTrust</span>
            <strong class:ok={compositePct >= 70} class:amber={compositePct < 70 && compositePct >= 40} class:bad={compositePct < 40}>
              {compositePct}%
            </strong>
          </div>
          <div class="bar-grid mono xs">
            {#if accPct !== null}
              <div class="bar-item">
                <div class="bar-lbl"><span class="mut">Accuracy</span><span>{accPct}%</span></div>
                <div class="bar-track"><span class="bar-fill ok-bg" style={`width: ${Math.min(100, accPct)}%`}></span></div>
              </div>
            {/if}
            {#if dispPct !== null}
              <div class="bar-item">
                <div class="bar-lbl"><span class="mut">Dispute-free</span><span>{dispPct}%</span></div>
                <div class="bar-track"><span class="bar-fill ok-bg" style={`width: ${Math.min(100, dispPct)}%`}></span></div>
              </div>
            {/if}
            {#if predPct !== null}
              <div class="bar-item">
                <div class="bar-lbl"><span class="mut">Utility</span><span>{predPct}%</span></div>
                <div class="bar-track"><span class="bar-fill amber-bg" style={`width: ${Math.min(100, predPct)}%`}></span></div>
              </div>
            {/if}
          </div>
        </div>
      {:else}
        <div class="xs mono mut">6D EigenTrust: No settled buyer ratings yet (subject to 50s newcomer cap).</div>
      {/if}
    </section>

    <!-- Block 3: Try Before You Buy (per_query HTTP 402 Micro-Probe) -->
    <section class="td-sec td-sep">
      <div class="td-head">
        <span class="td-kicker mono">3. TRY BEFORE YOU BUY · HTTP 402</span>
        {#if hasProbe}
          <span class="xs mono ok">{fmtSats(offer.queryPriceSats ?? 0)}s / query</span>
        {:else}
          <span class="xs mono mut">Spot only</span>
        {/if}
      </div>

      {#if hasProbe}
        <form class="probe-row" onsubmit={runProbeQuery}>
          <input
            type="text"
            class="in-probe"
            bind:value={probeQuestion}
            placeholder={brc100Allowed
              ? 'Ask 1 test question to inspect a live SPV fragment…'
              : 'Connect BRC-100 below to sign an HTTP 402 probe…'}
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
              VERIFIED SAMPLE ({probeRes.spvVerifiedCount} SPV ✓) · Paid {fmtSats(probeRes.paidSats)}s
              {#if probeRes.item?.grade} · Grade {probeRes.item.grade}{/if}
            </div>
            {#if probeRes.item?.text}
              <p class="sm probe-txt">{probeRes.item.text}</p>
            {:else}
              <p class="xs mut">Query returned 0 matching fragments.</p>
            {/if}
            {#if probeRes.truthNote}
              <div class="xs mut2">{probeRes.truthNote}</div>
            {/if}
          </div>
        {/if}
      {:else}
        <p class="xs mut m0">
          Seller did not publish an HTTP 402 query endpoint. Full capsule unlocks via atomic spot settlement.
        </p>
      {/if}
    </section>
  </div>

  <!-- Block 4: Sticky Footer (Unlocked Audit OR BRC-100 Custody Gate OR Cedar Guard OR Unlock CTA) -->
  <footer class="ins-foot">
    {#if unlockedBuy}
      <div class="unlocked-card" data-testid="inspector-unlocked-card">
        <div class="xs mono ok">
          UNLOCKED &amp; SPV VERIFIED · -{fmtSats(unlockedBuy.priceSats)}s
          {#if unlockedBuy.nmuGrade} · Grade {unlockedBuy.nmuGrade}{/if}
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
              class:warn-act={unlockedBuy.ratedOutcome === 'misleading'}
              disabled={ratingBusyId === unlockedBuy.dealId}
              onclick={() => unlockedBuy.dealId && onRateDeal(unlockedBuy.dealId, 'misleading')}
            >
              {unlockedBuy.ratedOutcome === 'misleading' ? 'Flagged' : 'Misleading'}
            </button>
          {/if}
        </div>
      </div>
    {:else if !brc100Allowed}
      <div class="brc-foot-gate" data-testid="inspector-brc100-gate">
        <div class="bfg-hd xs mono">
          <span class="bfg-dot" aria-hidden="true"></span>
          <strong class="amber">
            {brc100Code === 'BRC100_NETWORK_MISMATCH' ? 'BRC-100 NETWORK MISMATCH' : 'BRC-100 SIGNING REQUIRED'}
          </strong>
          {#if outOfPolicy && activeDecision}
            <span class="state-badge deny ml-auto">CEDAR DENY</span>
          {/if}
        </div>
        <p class="xs mut m0">
          {brc100Reason || 'Browse and inspect freely. Connect a BRC-100 Desktop Wallet to sign probes or unlock capsules.'}
        </p>
        {#if outOfPolicy && activeDecision && (activeDecision.reasons?.length ?? 0) > 0}
          <p class="xs bad m0">Policy note: {activeDecision.reasons[0]}</p>
        {/if}
        <button type="button" class="btn-pri full-btn" onclick={onOpenWalletSheet}>
          Connect BRC-100 to probe or unlock
        </button>
      </div>
    {:else if (needsOverride || outOfPolicy) && activeDecision}
      <div class="cedar-gate" role="alert" data-testid="inspector-cedar-gate">
        <div class="cg-head xs mono">
          <span class="state-badge deny">CEDAR DENY</span>
          <span class="mut2">{(activeDecision.violatedRules ?? []).join(', ')}</span>
        </div>
        <ul class="cg-reasons xs">
          {#each activeDecision.reasons ?? [] as reason}
            <li>{reason}</li>
          {/each}
        </ul>
        <div class="it-foot">
          <button
            type="button"
            class="btn-danger sm-btn"
            disabled={acquireBusyId !== null}
            onclick={() => onBuy(offer, true)}
          >
            {acquireBusyId === offer.id ? 'Executing…' : `Confirm 1-time override (${fmtSats(offer.priceSats)}s)`}
          </button>
          <button type="button" class="link-btn amber xs" onclick={onOpenPolicySettings}>
            Edit Cedar policy →
          </button>
          {#if needsOverride}
            <button type="button" class="link-btn xs ml-auto" onclick={onCancelOverride}>Cancel</button>
          {/if}
        </div>
      </div>
    {:else}
      <div class="buy-cta-wrap">
        <button
          type="button"
          class="btn-pri full-btn"
          disabled={acquireBusyId !== null}
          onclick={() => onBuy(offer, false)}
        >
          {acquireBusyId === offer.id
            ? 'Settling & decrypting…'
            : `Unlock full capsule (${fmtSats(offer.priceSats)} sats)`}
        </button>
        <span class="xs mut2">
          {offer.settlementMode === 'escrow' ? 'DisclosureSale escrow' : 'BRC-29 atomic reveal'} ({settlementAudit.label}) · Proofs show recorded + unaltered + schema-checked, never objective truth.
        </span>
      </div>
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
    padding: 0.78rem 1rem 0.72rem;
    border-bottom: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.34rem;
  }
  .ins-hd-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .ins-states {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    flex-wrap: wrap;
  }
  .back-mobile {
    display: none;
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink2);
    padding: 0.2rem 0.5rem;
    font-size: 12px;
    cursor: pointer;
  }
  .state-plain {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    font-weight: 600;
  }
  .state-badge {
    display: inline-flex;
    align-items: center;
    gap: 0.28rem;
    padding: 0.1rem 0.44rem;
    border-radius: 5px;
    border: 1px solid var(--line2);
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.04em;
  }
  .state-badge.probed,
  .state-badge.unlocked {
    border-color: var(--ok-line);
    background: var(--ok-soft);
    color: var(--ok);
  }
  .state-badge.deny {
    border-color: var(--bad-line);
    background: var(--bad-soft);
    color: var(--bad);
  }
  .ins-price {
    display: inline-flex;
    align-items: baseline;
    gap: 0.22rem;
    font-size: 15px;
  }
  .ins-title {
    margin: 0;
    font-size: 15px;
    font-weight: 650;
    color: var(--ink);
    line-height: 1.3;
  }
  .ins-sub {
    display: flex;
    align-items: center;
    gap: 0.34rem;
    flex-wrap: wrap;
  }
  .ins-body {
    padding: 0.8rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.76rem;
    flex: 1;
  }
  .td-sec {
    display: flex;
    flex-direction: column;
    gap: 0.42rem;
  }
  .td-sep {
    padding-top: 0.68rem;
    border-top: 1px dashed var(--line);
  }
  .td-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .td-kicker {
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.06em;
    color: var(--mut2);
  }
  .spec-strip {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    gap: 0.26rem 0.36rem;
    color: var(--ink2);
    line-height: 1.45;
  }
  .td-sum {
    margin: 0;
    color: var(--ink2);
    line-height: 1.45;
  }
  .td-preview {
    padding: 0.54rem 0.68rem;
    border-radius: 8px;
    border: 1px dashed var(--line2);
    background: var(--bg-deep);
    display: flex;
    flex-direction: column;
    gap: 0.26rem;
  }
  .td-preview.empty-prev {
    font-style: italic;
  }
  .td-prev-hd {
    display: flex;
    justify-content: space-between;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .td-prev-body {
    margin: 0;
    color: var(--ink);
    line-height: 1.48;
  }
  .td-metrics {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.45rem 0.85rem;
  }
  .td-m {
    display: flex;
    flex-direction: column;
    gap: 0.1rem;
  }
  .audit-qual {
    font-weight: 500;
  }
  .rep-bars {
    padding: 0.48rem 0.64rem;
    border-radius: 7px;
    border: 1px solid var(--line);
    background: var(--bg-deep);
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .rep-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .bar-grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.5rem;
  }
  .bar-item {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .bar-lbl {
    display: flex;
    justify-content: space-between;
    font-size: 10.5px;
    color: var(--ink2);
  }
  .bar-track {
    height: 4px;
    border-radius: 99px;
    background: var(--line);
    overflow: hidden;
  }
  .bar-fill {
    display: block;
    height: 100%;
    border-radius: 99px;
  }
  .ok-bg {
    background: var(--ok);
  }
  .amber-bg {
    background: var(--amber);
  }
  .probe-row {
    display: flex;
    gap: 0.45rem;
    align-items: center;
  }
  .in-probe {
    flex: 1;
    min-width: 0;
    padding: 0.38rem 0.62rem;
    border-radius: 7px;
    border: 1px solid var(--line2);
    background: var(--bg-deep);
    color: var(--ink);
    font-size: 12.5px;
  }
  .in-probe:disabled {
    opacity: 0.6;
  }
  .probe-out,
  .unlocked-card {
    padding: 0.54rem 0.68rem;
    border-radius: 8px;
    border: 1px solid var(--ok-line);
    background: var(--ok-soft);
    display: flex;
    flex-direction: column;
    gap: 0.34rem;
  }
  .probe-txt {
    margin: 0;
    color: var(--ink);
    line-height: 1.48;
  }
  .ins-foot {
    padding: 0.74rem 1rem 0.86rem;
    border-top: 1px solid var(--line);
    background: var(--bg-deep);
  }
  .buy-cta-wrap,
  .brc-foot-gate {
    display: flex;
    flex-direction: column;
    gap: 0.44rem;
  }
  .brc-foot-gate {
    padding: 0.6rem 0.74rem;
    border-radius: 8px;
    border: 1px solid var(--amber-line);
    background: var(--amber-soft);
  }
  .bfg-hd {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex-wrap: wrap;
  }
  .bfg-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .cedar-gate {
    padding: 0.6rem 0.74rem;
    border-radius: 8px;
    border: 1px solid var(--bad-line);
    background: var(--bad-soft);
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .cg-head {
    display: flex;
    gap: 0.45rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .cg-reasons {
    margin: 0;
    padding-left: 1.1rem;
    color: var(--ink);
    display: flex;
    flex-direction: column;
    gap: 0.15rem;
  }
  .it-foot {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .row-act {
    padding: 0.3rem 0.62rem;
    border-radius: 6px;
    border: 1px solid var(--line2);
    background: var(--surf);
    color: var(--ink);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .row-act.warn-act {
    border-color: var(--bad-line);
    color: var(--bad);
  }
  .row-act.pri,
  .btn-pri {
    border: 0;
    border-radius: 7px;
    padding: 0.42rem 0.78rem;
    background: var(--amber);
    color: var(--on-amber);
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
  }
  .btn-pri.full-btn {
    width: 100%;
    padding: 0.5rem 0.85rem;
    font-size: 13px;
  }
  .btn-pri.sm-btn {
    padding: 0.34rem 0.7rem;
  }
  .btn-danger {
    border: 0;
    border-radius: 7px;
    padding: 0.36rem 0.7rem;
    background: var(--bad);
    color: #fff;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
  }
  .btn-pri:disabled,
  .btn-danger:disabled,
  .row-act:disabled {
    opacity: 0.45;
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0.1rem 0.2rem;
    color: var(--mut);
    cursor: pointer;
  }
  .link-btn:hover {
    color: var(--ink);
  }
  .ml-auto {
    margin-left: auto;
  }
  .m0 {
    margin: 0;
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
  .ink2 {
    color: var(--ink2);
  }
  @media (max-width: 980px) {
    .back-mobile {
      display: inline-flex;
    }
  }
  @media (max-width: 680px) {
    .td-metrics,
    .bar-grid {
      grid-template-columns: 1fr;
    }
    .probe-row {
      flex-direction: column;
      align-items: stretch;
    }
  }
</style>
