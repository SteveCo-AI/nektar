<script lang="ts">
  import type { CitedSource, VerifyReceiptPayload } from '../lib/types'
  import { downloadReceiptBundle, proveReceiptBundle } from '../lib/api'
  import { prettyMemoryName, shortHash, shortSha } from '../lib/format'

  interface Props {
    data: VerifyReceiptPayload
    token?: string
    verifyUrl?: string
    borderless?: boolean
    stampAnimate?: boolean
    onOpenSource?: (shard: string, seq?: number) => void
    onToast?: (msg: string, isErr?: boolean) => void
  }

  let {
    data,
    token = '',
    verifyUrl = '',
    borderless = false,
    stampAnimate = false,
    onOpenSource,
    onToast
  }: Props = $props()

  let xray = $state(false)
  let pinnedCite = $state<number | null>(null)
  let hoveredCite = $state<number | null>(null)
  const activeCite = $derived(hoveredCite ?? pinnedCite)
  let showProof = $state(false)
  let exporting = $state(false)

  const isBox = $derived(data.kind === 'box' || (token || data.receiptToken || '').startsWith('nektarx1.'))
  const effectiveToken = $derived(token || data.receiptToken || data.receipt?.token || '')
  const effectiveUrl = $derived(
    effectiveToken ? `/verify#${encodeURIComponent(effectiveToken)}` : verifyUrl || data.receipt?.verifyUrl || ''
  )

  const verdictColor = $derived(
    data.verdict === 'green' ? 'ok' : data.verdict === 'amber' ? 'amber' : 'bad'
  )

  const hasBroadcastAnchor = $derived(
    Boolean((data.citationsMined ?? 0) > 0 || (data.sources ?? []).some((s) => Boolean(s.anchorTxid)))
  )

  const stampTitle = $derived(
    isBox
      ? data.verdict === 'green'
        ? 'Verified tool result'
        : 'Verification failed'
      : data.verdict === 'green'
        ? 'Verified & unaltered'
        : data.verdict === 'amber'
          ? hasBroadcastAnchor
            ? 'Time-stamped (confirming)'
            : 'Signed locally'
          : 'Not valid'
  )

  const stampDetail = $derived(
    isBox
      ? data.verdict === 'green'
        ? 'Signed output matches its verified input.'
        : data.reason || 'Tool check failed.'
      : data.verdict === 'green'
        ? 'Recorded, unaltered, and sealed in time.'
        : data.verdict === 'amber'
          ? hasBroadcastAnchor
            ? 'Signed and broadcast, awaiting block seal.'
            : 'Signed locally and unaltered, waiting for next seal.'
          : data.reason || 'Proof failed verification or was superseded.'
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

  function isDuplicateSnippet(snip?: string): boolean {
    const s = (snip ?? '').trim().toLowerCase()
    const a = (data.receipt?.answer ?? '').trim().toLowerCase()
    if (!s || !a) return false
    return a.includes(s) || s.includes(a)
  }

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
        onToast?.(res.error ?? 'Could not export proof file', true)
        return
      }
      const fname = downloadReceiptBundle(res.bundle, `receipt-${shortSha(effectiveToken.replace(/^nektar[rx]1\./, ''))}`)
      onToast?.(`Downloaded ${fname}`)
    } finally {
      exporting = false
    }
  }
</script>

<div class="xray" class:borderless>
  <div class="stamp {verdictColor}" class:stamp-in={stampAnimate}>
    <div class="stamp-ico" aria-hidden="true">
      {#if verdictColor === 'ok'}
        <svg viewBox="0 0 24 24" width="16" height="16">
          <path d="M5 13l4 4L19 7" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" stroke-linejoin="round" />
        </svg>
      {:else if verdictColor === 'amber'}
        <svg viewBox="0 0 24 24" width="16" height="16">
          <circle cx="12" cy="12" r="8" fill="none" stroke="currentColor" stroke-width="2" />
          <path d="M12 8v4l2.5 2" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" />
        </svg>
      {:else}
        <svg viewBox="0 0 24 24" width="16" height="16">
          <path d="M6 6l12 12M18 6L6 18" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" />
        </svg>
      {/if}
    </div>
    <div class="stamp-txt">
      <strong>{stampTitle}</strong>
      <span>{stampDetail}</span>
    </div>
  </div>

  {#if isBox}
    <div class="box-out-wrap">
      <div class="box-title">
        <strong>{data.receipt?.box || data.receipt?.skill || 'Tool'}</strong>
        {#if data.receipt?.version}<span class="mut">v{data.receipt.version}</span>{/if}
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
            onclick={() => {
              pinnedCite = pinnedCite === seg.sourceIndex ? null : (seg.sourceIndex ?? null)
              const src = sources.find((s) => s.index === seg.sourceIndex)
              if (src && onOpenSource) onOpenSource(src.shard, src.seq)
            }}
          >
            {seg.text}
          </button>
        {:else}
          <span class="ai-glue">{seg.text}</span>
        {/if}
      {/each}
    </p>
  {:else if data.reason && verdictColor !== 'bad'}
    <p class="reason">{data.reason}</p>
  {/if}

  <div class="act-bar">
    {#if effectiveToken && !isBox}
      <button type="button" class="act-pri" disabled={exporting} onclick={() => void exportBundle()}>
        {exporting ? 'Exporting…' : 'Download proof'}
      </button>
    {/if}
    {#if !isBox && segments.some((s) => s.verified)}
      <label class="xray-chk">
        <input type="checkbox" bind:checked={xray} />
        <span>Highlight proven words</span>
      </label>
    {/if}
    {#if effectiveToken}
      <button type="button" class="act-link" onclick={() => copy(effectiveToken, 'Proof code')}>Copy code</button>
    {/if}
    {#if effectiveUrl}
      <a class="act-link" href={effectiveUrl} target="_blank" rel="noreferrer">Open link ↗</a>
    {/if}
  </div>

  {#if sources.length > 0}
    <div class="sources" role="list">
      <div class="src-head">Cited memories</div>
      {#each sources as src (src.index)}
        <button
          type="button"
          class="src-row"
          class:glow={activeCite === src.index}
          onmouseenter={() => (hoveredCite = src.index)}
          onmouseleave={() => (hoveredCite = null)}
          onclick={() => onOpenSource?.(src.shard, src.seq)}
        >
          <div class="src-top">
            <span class="src-name">{prettyMemoryName(src.shard)}</span>
            <span class="src-state" class:ok={src.settled}>{src.settled ? 'Sealed' : 'Local'} →</span>
          </div>
          {#if src.snippet && !isDuplicateSnippet(src.snippet)}
            <p class="src-snip">{src.snippet}</p>
          {/if}
        </button>
      {/each}
    </div>
  {/if}

  <div class="x-foot">
    <p class="honesty">
      {data.truthNote || 'Confirms recorded and unaltered, never objective truth.'}
    </p>
    <button type="button" class="tech-btn" onclick={() => (showProof = !showProof)}>
      {showProof ? 'Hide details ▾' : 'Technical details ▸'}
    </button>
  </div>

  {#if showProof}
    <dl class="tech-kv mono">
      {#if effectiveToken}
        <dt>Proof code</dt>
        <dd>{shortHash(effectiveToken, 20, 12)}</dd>
      {/if}
      {#if data.reason}
        <dt>Check</dt>
        <dd>{data.reason}</dd>
      {/if}
      {#if data.citationsChecked !== undefined}
        <dt>Citations</dt>
        <dd>{data.citationsChecked} checked · {data.citationsMined ?? 0} sealed</dd>
      {/if}
      {#if data.receipt?.inputSha256}
        <dt>Input hash</dt>
        <dd>{shortHash(data.receipt.inputSha256, 14, 8)}</dd>
      {/if}
      {#if data.receipt?.outputSha256}
        <dt>Output hash</dt>
        <dd>{shortHash(data.receipt.outputSha256, 14, 8)}</dd>
      {/if}
      {#if data.receipt?.paymentTxId}
        <dt>Payment TX</dt>
        <dd>{shortHash(data.receipt.paymentTxId, 14, 8)}</dd>
      {/if}
    </dl>
  {/if}
</div>

<style>
  .xray {
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
    padding: 1rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
  }
  .xray.borderless {
    padding: 0;
    background: transparent;
    border: 0;
    border-radius: 0;
  }

  .stamp {
    display: flex;
    align-items: center;
    gap: 0.7rem;
    padding: 0.7rem 0.85rem;
    border-radius: var(--radius);
    border: 1px solid var(--line);
    background: var(--surf);
  }
  .stamp.ok {
    border-color: var(--ok-line);
    background: var(--ok-soft);
  }
  .stamp.amber {
    border-color: var(--amber-line);
    background: var(--amber-soft);
  }
  .stamp.bad {
    border-color: var(--bad-line);
    background: var(--bad-soft);
  }
  .stamp.stamp-in {
    animation: pop 240ms var(--ease);
  }
  @keyframes pop {
    0% {
      opacity: 0;
      transform: scale(1.03);
    }
    100% {
      opacity: 1;
      transform: scale(1);
    }
  }
  .stamp-ico {
    width: 28px;
    height: 28px;
    border-radius: 50%;
    border: 1.5px solid currentColor;
    display: grid;
    place-items: center;
    flex-shrink: 0;
  }
  .stamp.ok .stamp-ico,
  .stamp.ok strong {
    color: var(--ok);
  }
  .stamp.amber .stamp-ico,
  .stamp.amber strong {
    color: var(--amber);
  }
  .stamp.bad .stamp-ico,
  .stamp.bad strong {
    color: var(--bad);
  }
  .stamp-txt {
    display: flex;
    flex-direction: column;
    gap: 0.08rem;
  }
  .stamp-txt strong {
    font-size: var(--text-body);
    font-weight: 600;
  }
  .stamp-txt span {
    font-size: var(--text-sm);
    color: var(--ink2);
  }

  .answer {
    margin: 0;
    font-size: var(--text-body);
    line-height: 1.68;
    color: var(--ink);
  }
  .v-word {
    background: none;
    border: 0;
    border-bottom: 1.5px dotted var(--amber);
    color: var(--ink);
    font: inherit;
    padding: 0 1px 1px;
    cursor: pointer;
    transition: background-color 140ms var(--ease);
  }
  .v-word:hover,
  .v-word.active {
    background: var(--amber-soft);
    border-bottom-style: solid;
  }
  .ai-glue {
    transition: opacity 180ms var(--ease);
  }
  .answer.xray-on .ai-glue {
    opacity: 0.24;
  }
  .reason {
    margin: 0;
    color: var(--ink2);
    font-size: var(--text-body);
  }

  .act-bar {
    display: flex;
    align-items: center;
    gap: 0.85rem;
    flex-wrap: wrap;
  }
  .act-pri {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.38rem 0.78rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .act-pri:disabled {
    opacity: 0.45;
  }
  .xray-chk {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    font-size: var(--text-sm);
    color: var(--mut);
    cursor: pointer;
  }
  .xray-chk input {
    accent-color: var(--amber);
    margin: 0;
  }
  .act-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    text-decoration: none;
  }
  .act-link:hover {
    color: var(--ink);
  }

  .sources {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    padding-top: 0.65rem;
    border-top: 1px solid var(--line);
  }
  .src-head {
    font-size: var(--text-sm);
    color: var(--mut);
    margin-bottom: 0.15rem;
  }
  .src-row {
    width: 100%;
    text-align: left;
    background: none;
    border: 0;
    border-left: 2px solid transparent;
    border-radius: 0 7px 7px 0;
    padding: 0.45rem 0.6rem;
    color: inherit;
    cursor: pointer;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .src-row:hover,
  .src-row.glow {
    background: var(--surf);
    border-left-color: var(--amber);
  }
  .src-top {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
    font-size: var(--text-sm);
  }
  .src-name {
    font-weight: 600;
    color: var(--ink);
  }
  .src-state {
    color: var(--mut);
  }
  .src-state.ok {
    color: var(--ok);
  }
  .src-snip {
    margin: 0.2rem 0 0;
    font-size: var(--text-sm);
    color: var(--mut);
    line-height: 1.45;
  }

  .box-out-wrap {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .box-title {
    display: flex;
    gap: 0.45rem;
    align-items: baseline;
  }
  .box-out {
    margin: 0;
    padding: 0.65rem 0.8rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
    color: var(--ink2);
    white-space: pre-wrap;
    word-break: break-word;
  }

  .x-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding-top: 0.6rem;
    border-top: 1px solid var(--line);
  }
  .honesty {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--mut2);
  }
  .tech-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .tech-btn:hover {
    color: var(--ink);
  }
  .tech-kv {
    margin: 0;
    padding: 0.65rem 0.8rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    display: grid;
    grid-template-columns: 96px minmax(0, 1fr);
    gap: 0.28rem 0.65rem;
    font-size: var(--text-sm);
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
    word-break: break-all;
  }
  .mut {
    color: var(--mut);
  }
</style>
