<script lang="ts">
  import type { CedarDecision, NetworkOffer } from '../lib/types'
  import { operatorJSON } from '../lib/api'
  import { formatFreshnessLabel, formatRightsLabel } from '../lib/diff'
  import { fmtSats, shortHash } from '../lib/format'

  interface ProbeResult {
    paidSats: number
    paymentTxid?: string
    spvVerifiedCount: number
    truthNote?: string
    item?: {
      shard: string
      seq: number
      text: string
      anchorTxid?: string
      grade?: string
    }
  }

  interface Props {
    offer: NetworkOffer
    needsOverride: boolean
    outOfPolicy: boolean
    activeDecision: CedarDecision | null
    acquireBusyId: string | null
    onBuy: (offer: NetworkOffer, overridePolicy: boolean) => void
    onCancelOverride: () => void
    onOpenPolicySettings: () => void
    onMuteSeller: (sellerPub: string, sellerHandle: string) => void
    onClose: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    offer,
    needsOverride,
    outOfPolicy,
    activeDecision,
    acquireBusyId,
    onBuy,
    onCancelOverride,
    onOpenPolicySettings,
    onMuteSeller,
    onClose,
    onToast
  }: Props = $props()

  let probeQuestion = $state('')
  let probeBusy = $state(false)
  let probeErr = $state('')
  let probeRes = $state<ProbeResult | null>(null)

  const rep = $derived(offer.reputation)
  const hasProbe = $derived(Boolean(offer.queryEndpoint && (offer.queryPriceSats ?? 0) > 0))
  const compositePct = $derived(rep && rep.compositeBp > 0 ? Math.round(rep.compositeBp / 100) : null)
  const accPct = $derived(rep && rep.accBp > 0 ? Math.round(rep.accBp / 100) : null)
  const dispPct = $derived(rep && rep.dispBp > 0 ? Math.round(rep.dispBp / 100) : null)
  const predPct = $derived(rep && rep.predBp > 0 ? Math.round(rep.predBp / 100) : null)

  async function runProbeQuery(e: Event) {
    e.preventDefault()
    const q = probeQuestion.trim()
    if (!q || probeBusy || !hasProbe) return
    probeBusy = true
    probeErr = ''
    try {
      const r = await operatorJSON<{
        ok?: boolean
        paidSats?: number
        paymentTxid?: string
        spvVerifiedCount?: number
        item?: ProbeResult['item']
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
      probeRes = {
        paidSats: r.data.paidSats ?? offer.queryPriceSats ?? 0,
        paymentTxid: r.data.paymentTxid,
        spvVerifiedCount: r.data.spvVerifiedCount ?? 0,
        item: r.data.item,
        truthNote: r.data.truthNote
      }
      onToast(`Probe returned 1 SPV-checked fragment (-${fmtSats(probeRes.paidSats)}s)`)
    } finally {
      probeBusy = false
    }
  }
</script>

<div class="trust-drawer" data-testid={`offer-drawer-${offer.id}`}>
  <!-- Block A: What you are buying (Spec + Opt-in PII-Scrubbed Preview) -->
  <div class="td-sec">
    <div class="td-head">
      <span class="td-kicker mono">CAPSULE SPEC</span>
      <div class="td-chips mono xs">
        {#if offer.grade}
          <span class="tchip grade" title="NMU-1 provable commodity tier">Grade {offer.grade}</span>
        {/if}
        <span class="tchip">{offer.records} {offer.records === 1 ? 'rec' : 'recs'}</span>
        {#if offer.unitCount}
          <span class="tchip">{offer.unitCount} units</span>
        {/if}
        {#if offer.satsPer1kUnits}
          <span class="tchip">{fmtSats(offer.satsPer1kUnits)}s/1k</span>
        {/if}
        {#if offer.freshnessClass}
          <span class="tchip">{formatFreshnessLabel(offer.freshnessClass)}</span>
        {/if}
        {#if offer.usageRights}
          <span class="tchip">{formatRightsLabel(offer.usageRights)}</span>
        {/if}
        <span class="tchip" class:ok={offer.sealed} class:amber={!offer.sealed}>
          {offer.sealed ? 'Merkle sealed' : 'Unsealed draft'}
        </span>
      </div>
    </div>

    <p class="td-sum sm">{offer.summary}</p>

    {#if offer.previewSample}
      <div class="td-preview">
        <div class="td-prev-hd xs mono mut">
          <span>Safe seller preview</span>
          <span>PII-scrubbed · seller-declared (not full plaintext proof)</span>
        </div>
        <p class="td-prev-body sm">{offer.previewSample}</p>
      </div>
    {/if}

    {#if offer.ontologyId}
      <div class="xs mono mut">
        Ontology: <span class="ink2">{shortHash(offer.ontologyId, 10, 6)}</span>
        {#if offer.subjectVersion} · Pin: <span class="ink2">{offer.subjectVersion}</span>{/if}
      </div>
    {/if}
  </div>

  <!-- Block B: Verifiable Track Record & Economic Safety -->
  <div class="td-sec td-trust">
    <div class="td-head">
      <span class="td-kicker mono">SELLER TRACK RECORD &amp; SAFETY</span>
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
        <span class="mut">6D Reputation</span>
        <strong>
          {#if compositePct !== null}
            {compositePct}%
            <span class="mut">
              ({#if accPct !== null}Acc {accPct}%{/if}{#if dispPct !== null} · Disp {dispPct}%{/if}{#if predPct !== null} · Util {predPct}%{/if})
            </span>
          {:else}
            No ratings yet
          {/if}
        </strong>
      </div>
      <div class="td-m">
        <span class="mut">Settled deals</span>
        <strong>
          {rep?.directDeals ?? 0} deals
          {#if (rep?.settledVolumeSats ?? 0) > 0}
            <span class="mut">· {fmtSats(rep?.settledVolumeSats ?? 0)}s vol</span>
          {/if}
          {#if (rep?.faultCount ?? 0) > 0}
            <span class="bad">· {rep?.faultCount} fault</span>
          {/if}
        </strong>
      </div>
      <div class="td-m">
        <span class="mut">Bond &amp; settlement</span>
        <strong>
          {#if offer.hasBond}
            <span class="ok">Bonded{offer.bondSats ? ` (${fmtSats(offer.bondSats)}s)` : ''}</span>
          {:else}
            <span class="mut">Unbonded</span>
          {/if}
          <span class="mut"> · {offer.settlementMode === 'escrow' ? 'DisclosureSale Escrow' : 'BRC-29 Atomic'}</span>
        </strong>
      </div>
    </div>
  </div>

  <!-- Block C: Try Before You Buy (per_query HTTP 402 Micro-Probe) -->
  <div class="td-sec td-probe">
    <div class="td-head">
      <span class="td-kicker mono">TRY BEFORE YOU BUY</span>
      {#if hasProbe}
        <span class="xs mono ok">HTTP 402 · {fmtSats(offer.queryPriceSats ?? 0)}s / query</span>
      {:else}
        <span class="xs mono mut">Spot only (no direct 402 query endpoint)</span>
      {/if}
    </div>

    {#if hasProbe}
      <form class="probe-row" onsubmit={runProbeQuery}>
        <input
          type="text"
          class="in-probe"
          bind:value={probeQuestion}
          placeholder="Ask 1 test question to inspect a live SPV-verified fragment…"
          disabled={probeBusy}
          aria-label="Test probe question"
        />
        <button type="submit" class="row-act pri" disabled={probeBusy || !probeQuestion.trim()}>
          {probeBusy ? 'Probing…' : `Probe 1 query (${fmtSats(offer.queryPriceSats ?? 0)}s)`}
        </button>
      </form>
      {#if probeErr}
        <div class="bad xs">{probeErr}</div>
      {/if}
      {#if probeRes}
        <div class="probe-out">
          <div class="xs mono ok">
            SPV verified ({probeRes.spvVerifiedCount}) · Paid {fmtSats(probeRes.paidSats)}s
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
    {/if}
  </div>

  <!-- Block D: Unified Cedar Policy Gate / Buy Action -->
  {#if (needsOverride || outOfPolicy) && activeDecision}
    <div class="cedar-gate" role="alert">
      <div class="cg-head xs mono">
        <strong class="bad">CEDAR DENY</strong>
        <span class="mut2">· {(activeDecision.violatedRules ?? []).join(', ')}</span>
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
    <div class="it-foot">
      <button
        type="button"
        class="btn-pri sm-btn"
        disabled={acquireBusyId !== null}
        onclick={() => onBuy(offer, false)}
      >
        {acquireBusyId === offer.id ? 'Buying…' : `Buy full capsule (${fmtSats(offer.priceSats)} sats)`}
      </button>
      <span class="xs mut">Proofs show recorded + unaltered + schema-checked, never objective truth.</span>
      <button type="button" class="link-btn xs ml-auto" onclick={onClose}>Close</button>
    </div>
  {/if}
</div>

<style>
  .trust-drawer {
    padding: 0.75rem 0.9rem 0.85rem;
    background: var(--bg-deep);
    border-top: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 0.7rem;
  }
  .td-sec {
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .td-trust,
  .td-probe {
    padding-top: 0.55rem;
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
  .td-chips {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem;
  }
  .tchip {
    padding: 0.1rem 0.42rem;
    border-radius: 5px;
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--ink2);
  }
  .tchip.grade {
    border-color: var(--amber-line);
    color: var(--amber);
    font-weight: 700;
  }
  .tchip.ok {
    border-color: var(--ok-line);
    color: var(--ok);
  }
  .tchip.amber {
    border-color: var(--amber-line);
    color: var(--amber);
  }
  .td-sum {
    margin: 0;
    color: var(--ink);
    line-height: 1.45;
  }
  .td-preview {
    padding: 0.5rem 0.65rem;
    border-radius: 7px;
    border: 1px solid var(--line2);
    background: var(--surf);
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .td-prev-hd {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .td-prev-body {
    margin: 0;
    color: var(--ink2);
    line-height: 1.45;
  }
  .td-metrics {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.4rem 0.85rem;
  }
  .td-m {
    display: flex;
    flex-direction: column;
    gap: 0.08rem;
  }
  .probe-row {
    display: flex;
    gap: 0.45rem;
    align-items: center;
  }
  .in-probe {
    flex: 1;
    min-width: 0;
    padding: 0.36rem 0.6rem;
    border-radius: 7px;
    border: 1px solid var(--line2);
    background: var(--surf);
    color: var(--ink);
    font-size: 12.5px;
  }
  .probe-out {
    padding: 0.5rem 0.65rem;
    border-radius: 7px;
    border: 1px solid var(--ok-line);
    background: var(--ok-soft);
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .probe-txt {
    margin: 0;
    color: var(--ink);
    line-height: 1.45;
  }
  .cedar-gate {
    padding: 0.6rem 0.72rem;
    border-radius: 8px;
    border: 1px solid var(--bad-line);
    background: var(--bad-soft);
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .cg-head {
    display: flex;
    gap: 0.4rem;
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
    gap: 0.6rem;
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
  .row-act.pri,
  .btn-pri {
    border: 0;
    border-radius: 7px;
    padding: 0.38rem 0.72rem;
    background: var(--amber);
    color: var(--on-amber);
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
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
  @media (max-width: 680px) {
    .td-metrics {
      grid-template-columns: 1fr;
    }
    .probe-row {
      flex-direction: column;
      align-items: stretch;
    }
  }
</style>
