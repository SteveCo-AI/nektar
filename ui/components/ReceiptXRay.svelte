<script lang="ts">
  import type { CitedSource, VerifyReceiptPayload } from '../lib/types'
  import { downloadReceiptBundle, proveReceiptBundle } from '../lib/api'
  import { prettyMemoryName, shortHash, shortSha } from '../lib/format'

  interface Props {
    data: VerifyReceiptPayload
    token?: string
    verifyUrl?: string
    compact?: boolean
    onOpenSource?: (shard: string, path?: string) => void
    onDismiss?: () => void
    onToast?: (msg: string, isErr?: boolean) => void
  }

  let { data, token = '', verifyUrl = '', compact = false, onOpenSource, onDismiss, onToast }: Props = $props()

  let xray = $state(false)
  let pinnedCite = $state<number | null>(null)
  let hoveredCite = $state<number | null>(null)
  const activeCite = $derived(hoveredCite ?? pinnedCite)
  let showProof = $state(false)
  let exporting = $state(false)

  const isBox = $derived(data.kind === 'box' || (token || data.receiptToken || '').startsWith('nektarx1.'))
  const effectiveToken = $derived(token || data.receiptToken || data.receipt?.token || '')
  const effectiveUrl = $derived(
    effectiveToken
      ? `/verify#${encodeURIComponent(effectiveToken)}`
      : (verifyUrl || data.receipt?.verifyUrl || '')
  )

  const verdictColor = $derived(
    data.verdict === 'green' ? 'ok' : data.verdict === 'amber' ? 'amber' : 'bad'
  )

  const hasBroadcastAnchor = $derived(
    Boolean((data.citationsMined ?? 0) > 0 || (data.sources ?? []).some((s) => Boolean(s.anchorTxid)))
  )

  const verdictLabel = $derived(
    isBox
      ? data.verdict === 'green'
        ? 'Box receipt · Verified'
        : 'Box receipt · Failed'
      : data.verdict === 'green'
        ? 'Memory receipt · Block anchored'
        : data.verdict === 'amber'
          ? hasBroadcastAnchor
            ? 'Memory receipt · Broadcast (SPV ancestry)'
            : 'Memory receipt · Signed draft'
          : 'Memory receipt · Failed'
  )

  type Segment = { verified: boolean; text: string; sourceIndex?: number }

  const segments = $derived.by<Segment[]>(() => {
    const answer = data.receipt?.answer ?? ''
    if (!answer) return []
    const spans = (data.verifiedSpans ?? []).slice().sort((a, b) => a.start - b.start)
    if (!spans.length) return [{ verified: false, text: answer }]
    const out: Segment[] = []
    let pos = 0
    for (const sp of spans) {
      if (sp.start < pos || sp.end > answer.length) continue
      if (sp.start > pos) out.push({ verified: false, text: answer.slice(pos, sp.start) })
      out.push({ verified: true, text: answer.slice(sp.start, sp.end), sourceIndex: sp.sourceIndex })
      pos = sp.end
    }
    if (pos < answer.length) out.push({ verified: false, text: answer.slice(pos) })
    return out
  })

  const sources = $derived<CitedSource[]>(data.sources ?? [])

  async function copy(val: string, label: string) {
    if (!val) return
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast?.(`${label} copied`)
  }

  async function exportBundle() {
    if (!effectiveToken || isBox || exporting) return
    exporting = true
    try {
      let res = await proveReceiptBundle({ token: effectiveToken })
      if (!res.ok && res.error && res.error.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ token: effectiveToken, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast?.(res.error ?? 'Could not export .receipt.json', true)
        return
      }
      downloadReceiptBundle(res.bundle, `receipt-${shortSha(effectiveToken.replace(/^nektar[rx]1\./, ''))}`)
      onToast?.('Downloaded standalone .receipt.json')
    } finally {
      exporting = false
    }
  }
</script>

<div class="xray-card" class:compact>
  <div class="x-head">
    <span class="status {verdictColor}">
      <span class="sdot"></span>
      {verdictLabel}
    </span>
    <div class="x-actions">
      {#if !isBox && segments.some((s) => s.verified)}
        <label class="xray-toggle">
          <input type="checkbox" bind:checked={xray} />
          <span>Dim AI phrasing</span>
        </label>
      {/if}
      {#if effectiveToken && !isBox}
        <button type="button" class="link-btn accent" disabled={exporting} onclick={() => void exportBundle()}>
          {exporting ? 'Exporting…' : 'Download .receipt.json'}
        </button>
      {/if}
      {#if effectiveToken}
        <button type="button" class="link-btn" onclick={() => copy(effectiveToken, 'Receipt token')}>
          Copy token
        </button>
      {/if}
      {#if effectiveUrl}
        <a class="link-btn" href={effectiveUrl} target="_blank" rel="noreferrer">Open /verify ↗</a>
      {/if}
      {#if onDismiss}
        <button type="button" class="link-btn" onclick={onDismiss} aria-label="Dismiss receipt">✕</button>
      {/if}
    </div>
  </div>

  {#if isBox}
    <div class="box-summary">
      <div class="box-title">
        <strong>{data.receipt?.box || data.receipt?.skill || 'WASM Box'}</strong>
        {#if data.receipt?.version}<span class="mut">v{data.receipt.version}</span>{/if}
        {#if data.receipt?.executionMode}<span class="mut">· {data.receipt.executionMode}</span>{/if}
        {#if data.receipt?.paidSats}<span class="num mut">· {data.receipt.paidSats} sats</span>{/if}
      </div>
      {#if data.receipt?.output}
        <pre class="box-out mono">{data.receipt.output}</pre>
      {/if}
    </div>
  {:else if data.receipt?.answer}
    <p class="answer" class:xray-on={xray}>
      {#each segments as seg}
        {#if seg.verified}
          <button
            type="button"
            class="v-word"
            class:active={activeCite === seg.sourceIndex}
            onmouseenter={() => (hoveredCite = seg.sourceIndex ?? null)}
            onmouseleave={() => (hoveredCite = null)}
            onclick={() => (pinnedCite = pinnedCite === seg.sourceIndex ? null : (seg.sourceIndex ?? null))}
          >
            {seg.text}
          </button>
        {:else}
          <span class="ai-glue">{seg.text}</span>
        {/if}
      {/each}
    </p>
  {:else if data.reason}
    <p class="reason">{data.reason}</p>
  {/if}

  {#if sources.length > 0}
    {#snippet sourceBody(src: CitedSource)}
      <div class="src-top">
        <span class="src-left">
          <span class="src-mem">{prettyMemoryName(src.shard)}</span>
          {#if src.path}
            <span class="src-path mono">{src.path}</span>
          {/if}
        </span>
        <span class="src-meta">
          {#if src.author || src.authorHandle}{src.author || src.authorHandle} · {/if}
          {src.settled ? 'BSV Anchored ✓' : 'Local Memory'}
          {#if onOpenSource}<span class="src-open">Open →</span>{/if}
        </span>
      </div>
      {#if src.snippet}
        <p class="src-snip">{src.snippet}</p>
      {/if}
    {/snippet}

    <div class="sources" role="list">
      <div class="src-head">
        Cited from {sources.length === 1 ? 'Memory' : `${sources.length} Memories`}
      </div>
      {#each sources as src (src.index)}
        {#if onOpenSource}
          <button
            type="button"
            class="src-row clickable"
            class:glow={activeCite === src.index}
            onmouseenter={() => (hoveredCite = src.index)}
            onmouseleave={() => (hoveredCite = null)}
            onclick={() => onOpenSource?.(src.shard, src.path)}
          >
            {@render sourceBody(src)}
          </button>
        {:else}
          <div
            class="src-row"
            class:glow={activeCite === src.index}
            onmouseenter={() => (hoveredCite = src.index)}
            onmouseleave={() => (hoveredCite = null)}
            role="listitem"
          >
            {@render sourceBody(src)}
          </div>
        {/if}
      {/each}
    </div>
  {/if}

  <div class="x-foot">
    <p class="honesty">
      {data.truthNote || 'Proofs establish recorded, unaltered, and derivable, never objective truth.'}
    </p>
    <button type="button" class="proof-toggle" onclick={() => (showProof = !showProof)}>
      {showProof ? 'Hide cryptographic proof ▾' : 'Cryptographic proof ▸'}
    </button>
  </div>

  {#if showProof}
    <dl class="proof-kv mono">
      {#if effectiveToken}
        <dt>Receipt</dt>
        <dd>{shortHash(effectiveToken, 24, 14)}</dd>
      {/if}
      {#if data.reason}
        <dt>Check</dt>
        <dd>{data.reason}</dd>
      {/if}
      {#if data.citationsChecked !== undefined}
        <dt>Citations</dt>
        <dd>{data.citationsChecked} checked · {data.citationsMined ?? 0} anchored</dd>
      {/if}
      {#if data.receipt?.inputSha256}
        <dt>Input hash</dt>
        <dd>{shortHash(data.receipt.inputSha256, 16, 10)}</dd>
      {/if}
      {#if data.receipt?.outputSha256}
        <dt>Output hash</dt>
        <dd>{shortHash(data.receipt.outputSha256, 16, 10)}</dd>
      {/if}
      {#if data.receipt?.paymentTxId}
        <dt>Payment TX</dt>
        <dd>{shortHash(data.receipt.paymentTxId, 16, 10)}</dd>
      {/if}
      {#if data.receipt?.commitHash}
        <dt>Box commit</dt>
        <dd>{shortHash(data.receipt.commitHash, 16, 10)}</dd>
      {/if}
    </dl>
  {/if}
</div>

<style>
  .xray-card {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    padding: 1rem 1.15rem;
    display: flex;
    flex-direction: column;
    gap: 0.8rem;
  }
  .xray-card.compact {
    padding: 0.85rem 0.95rem;
  }
  .x-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .status {
    display: inline-flex;
    align-items: center;
    gap: 0.42rem;
    font-size: var(--text-sm);
    font-weight: 600;
  }
  .sdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: currentColor;
  }
  .status.ok { color: var(--ok); }
  .status.amber { color: var(--amber); }
  .status.bad { color: var(--bad); }
  .x-actions {
    display: flex;
    align-items: center;
    gap: 0.9rem;
    flex-wrap: wrap;
  }
  .xray-toggle {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    font-size: var(--text-sm);
    color: var(--mut);
    cursor: pointer;
    user-select: none;
  }
  .xray-toggle input {
    accent-color: var(--amber);
    margin: 0;
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    text-decoration: none;
    transition: color 140ms var(--ease);
  }
  .link-btn:hover { color: var(--ink); }
  .link-btn.accent { color: var(--amber); }
  .answer {
    margin: 0;
    font-size: 15px;
    line-height: 1.72;
    color: var(--ink);
  }
  .v-word {
    background: none;
    border: 0;
    border-bottom: 1.5px dotted var(--amber);
    color: var(--ink);
    font: inherit;
    padding: 0 1px 1px;
    border-radius: 2px;
    cursor: pointer;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .v-word:hover,
  .v-word.active {
    border-bottom-style: solid;
    background: var(--amber-soft);
  }
  .ai-glue {
    transition: opacity 180ms var(--ease);
  }
  .answer.xray-on .ai-glue {
    opacity: 0.22;
  }
  .reason {
    margin: 0;
    color: var(--ink2);
    font-size: var(--text-body);
  }
  .box-summary {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  .box-title {
    display: flex;
    align-items: baseline;
    gap: 0.45rem;
    flex-wrap: wrap;
    font-size: var(--text-body);
  }
  .box-out {
    margin: 0;
    padding: 0.7rem 0.85rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
    color: var(--ink2);
    overflow-x: auto;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .sources {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
    border-top: 1px solid var(--line);
    padding-top: 0.55rem;
  }
  .src-head {
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    color: var(--mut2);
    padding: 0 0.65rem 0.2rem;
  }
  .src-row {
    width: 100%;
    text-align: left;
    background: none;
    border: 0;
    padding: 0.55rem 0.65rem;
    border-left: 2px solid transparent;
    border-radius: 0 6px 6px 0;
    color: inherit;
    font: inherit;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .src-row.clickable {
    cursor: pointer;
  }
  .src-row.clickable:hover,
  .src-row.glow {
    border-left-color: var(--amber);
    background: var(--amber-soft);
  }
  .src-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
    font-size: var(--text-sm);
  }
  .src-left {
    display: inline-flex;
    align-items: baseline;
    gap: 0.45rem;
    min-width: 0;
    flex-wrap: wrap;
  }
  .src-mem {
    font-weight: 600;
    color: var(--ink);
  }
  .src-path {
    font-size: 11.5px;
    color: var(--mut);
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 4px;
    padding: 0.05rem 0.35rem;
  }
  .src-meta {
    color: var(--mut);
    font-size: 12px;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
  }
  .src-open {
    color: var(--amber);
    font-weight: 600;
    margin-left: 0.15rem;
  }
  .src-snip {
    margin: 0.25rem 0 0;
    font-size: var(--text-sm);
    color: var(--mut);
    line-height: 1.5;
  }
  .x-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding-top: 0.55rem;
    border-top: 1px solid var(--line);
  }
  .honesty {
    margin: 0;
    font-size: 12px;
    color: var(--mut2);
    max-width: 56ch;
  }
  .proof-toggle {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
  }
  .proof-toggle:hover { color: var(--ink); }
  .proof-kv {
    margin: 0;
    padding: 0.7rem 0.85rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    display: grid;
    grid-template-columns: 110px minmax(0, 1fr);
    gap: 0.3rem 0.75rem;
    font-size: 12px;
  }
  .proof-kv dt { color: var(--mut2); }
  .proof-kv dd {
    margin: 0;
    color: var(--ink2);
    word-break: break-all;
  }
  .mut { color: var(--mut); }
</style>
