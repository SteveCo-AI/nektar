<script lang="ts">
  import type { CitedSource, VerifyReceiptPayload } from '../lib/types'
  import { downloadReceiptBundle, postJSON, proveReceiptBundle } from '../lib/api'
  import { prettyMemoryName, shortHash, shortSha } from '../lib/format'
  import { clearanceTierForLevel, evaluateFourPointTrust } from '../lib/trust'

  interface Props {
    data: VerifyReceiptPayload
    token?: string
    verifyUrl?: string
    borderless?: boolean
    stampAnimate?: boolean
    onOpenSource?: (shard: string, seq?: number) => void
    onOpenMemory?: (shard: string, seq?: number) => void
    onRefresh?: () => Promise<void>
    onToast?: (msg: string, isErr?: boolean) => void
  }

  let {
    data,
    token = '',
    verifyUrl = '',
    borderless = false,
    stampAnimate = false,
    onOpenSource,
    onOpenMemory,
    onRefresh,
    onToast
  }: Props = $props()

  let xray = $state(false)
  let pinnedCite = $state<number | null>(null)
  let hoveredCite = $state<number | null>(null)
  const activeCite = $derived(hoveredCite ?? pinnedCite)
  let showProof = $state(false)
  let exporting = $state(false)
  let savingDerived = $state(false)
  let savedDerived = $state<{ shard: string; seq: number } | null>(null)
  let asOfBlock = $state<number | null>(null)
  let asOfBusy = $state(false)
  let overrideData = $state<VerifyReceiptPayload | null>(null)

  // Floating correlated-memory preview position relative to .answer-stage
  let stageEl = $state<HTMLDivElement | null>(null)
  let popPos = $state<{ x: number; y: number; below: boolean; sourceIndex: number } | null>(null)

  const activeData = $derived(overrideData ?? data)
  const isBox = $derived(activeData.kind === 'box' || (token || activeData.receiptToken || '').startsWith('nektarx1.'))
  const effectiveToken = $derived(token || activeData.receiptToken || activeData.receipt?.token || '')
  const effectiveUrl = $derived(
    effectiveToken ? `/verify#${encodeURIComponent(effectiveToken)}` : verifyUrl || activeData.receipt?.verifyUrl || ''
  )

  let lastBaseKey = ''
  $effect(() => {
    const k = `${token}:${data.receiptToken ?? ''}:${data.verdict ?? ''}`
    if (k !== lastBaseKey) {
      lastBaseKey = k
      savedDerived = null
      overrideData = null
      asOfBlock = null
      showProof = data.verdict !== 'green'
    }
  })

  const trust = $derived(activeData.trustReport ?? null)
  const trustChecks = $derived(!isBox ? evaluateFourPointTrust(activeData) : [])
  const passedChecksCount = $derived(trustChecks.filter((c) => c.status === 'pass').length)
  const hasWarnOrFail = $derived(trustChecks.some((c) => c.status !== 'pass') || activeData.verdict !== 'green')

  const proofTypeLabel = $derived.by(() => {
    if (isBox) return 'Sandboxed Tool Run'
    if (trust?.zkClearanceHidden || trust?.proofMode === 'zk_private') return 'Private ZK Proof'
    if (trust?.proofMode === 'formal_derivation' || trust?.proofMode === 'derivation') return 'Derived by Rules'
    return 'Direct Quote'
  })

  const historicalCheckBlocks = $derived.by(() => {
    const set = new Set<number>()
    if (trust?.consensusBlockHeight && trust.consensusBlockHeight > 0) set.add(trust.consensusBlockHeight)
    for (const src of data.sources ?? []) {
      if (src.blockHeight && src.blockHeight > 0) set.add(src.blockHeight)
    }
    return Array.from(set).sort((a, b) => b - a)
  })

  async function selectAsOfBlock(nextBlock: number | null) {
    asOfBlock = nextBlock
    if (!effectiveToken || isBox) return
    if (nextBlock === null) {
      overrideData = null
      return
    }
    asOfBusy = true
    try {
      const r = await fetch(`/v1/verify/${encodeURIComponent(effectiveToken)}?asOfBlock=${nextBlock}`, {
        headers: { accept: 'application/json' }
      })
      if (r.ok) {
        overrideData = (await r.json()) as VerifyReceiptPayload
      }
    } finally {
      asOfBusy = false
    }
  }

  const verdictColor = $derived(
    activeData.verdict === 'green' ? 'ok' : activeData.verdict === 'amber' ? 'amber' : 'bad'
  )

  const hasBroadcastAnchor = $derived(
    Boolean((activeData.citationsMined ?? 0) > 0 || (activeData.sources ?? []).some((s) => Boolean(s.anchorTxid)))
  )

  const zkAtt = $derived(activeData.zkAttestation ?? null)
  const zkTone = $derived<'ok' | 'amber' | 'bad'>(
    !zkAtt ? 'amber' : !zkAtt.policyAllowed ? 'bad' : zkAtt.mainnetEligible ? 'ok' : 'amber'
  )
  const zkTierLabel = $derived(
    !zkAtt
      ? ''
      : zkAtt.zkTier === 'gear2_groth16'
        ? 'Gear 2 · BN254 Groth16 (Experimental)'
        : 'Gear 1 · BN254 PLONK (Experimental)'
  )

  const isInvalidToken = $derived(
    Boolean(activeData.reason && /invalid receipt|encoding|malformed|decode/i.test(activeData.reason))
  )

  const okHeadline = $derived(
    isBox
      ? activeData.verdict === 'green'
        ? 'Verified · Sandboxed tool output'
        : 'Verification failed'
      : isInvalidToken
        ? 'Invalid receipt token'
        : trust?.keyStatus === 'revoked'
          ? 'Rejected · Signing key revoked'
          : trust?.clearanceSatisfied === false
            ? 'Blocked · Private memory lock'
            : zkAtt && !zkAtt.policyAllowed
              ? 'Blocked by safety rule'
              : activeData.verdict === 'green'
                ? trust?.verifiedAsOfBlock
                  ? `Verified as of Block #${trust.verifiedAsOfBlock.toLocaleString()}`
                  : 'Verified · Matches saved memories'
                : activeData.verdict === 'amber'
                  ? hasBroadcastAnchor
                    ? 'Signed · Confirming on-chain'
                    : 'Saved locally · Not yet sealed'
                  : 'Integrity check failed'
  )

  type Segment = { verified: boolean; text: string; sourceIndex?: number }

  // Build smooth phrase-level segments by merging adjacent verified words from the same correlated memory
  const segments = $derived.by<Segment[]>(() => {
    const answer = activeData.receipt?.answer ?? ''
    if (!answer) return []
    const spans = (activeData.verifiedSpans ?? []).slice().sort((a, b) => a.start - b.start)
    if (!spans.length) return [{ verified: false, text: answer }]

    const merged: Array<{ start: number; end: number; sourceIndex: number }> = []
    for (const sp of spans) {
      if (sp.start < 0 || sp.end > answer.length || sp.start >= sp.end) continue
      const prev = merged[merged.length - 1]
      if (prev && sp.start < prev.end) continue
      if (prev && prev.sourceIndex === sp.sourceIndex) {
        const gap = answer.slice(prev.end, sp.start)
        // Merge words from the same source when separated only by whitespace or short punctuation/connectors
        if (/^[\s,;:()–—-]{1,4}$/.test(gap) || /^\s+(?:of|for|in|on|to|at|by|the|a|an|is|was|for|and|or|under|with|after)\s+$/i.test(gap)) {
          prev.end = sp.end
          continue
        }
      }
      merged.push({ start: sp.start, end: sp.end, sourceIndex: sp.sourceIndex })
    }

    const out: Segment[] = []
    let pos = 0
    for (const sp of merged) {
      if (sp.start > pos) out.push({ verified: false, text: answer.slice(pos, sp.start) })
      out.push({ verified: true, text: answer.slice(sp.start, sp.end), sourceIndex: sp.sourceIndex })
      pos = sp.end
    }
    if (pos < answer.length) out.push({ verified: false, text: answer.slice(pos) })
    return out
  })

  const sources = $derived<CitedSource[]>(activeData.sources ?? [])

  const hoveredSource = $derived<CitedSource | null>(
    popPos ? sources.find((s) => s.index === popPos!.sourceIndex) ?? null : null
  )

  function showPopoverForEl(el: HTMLElement, sourceIndex?: number) {
    if (!sourceIndex) return
    hoveredCite = sourceIndex
    if (!stageEl) {
      popPos = { x: 16, y: 0, below: true, sourceIndex }
      return
    }
    const stageRect = stageEl.getBoundingClientRect()
    const rects = el.getClientRects()
    const baseRect = el.getBoundingClientRect()
    const placeBelow = baseRect.bottom + 180 <= window.innerHeight || baseRect.top < 240
    const anchorRect =
      rects.length > 0 ? (placeBelow ? rects[rects.length - 1] : rects[0]) : baseRect
    const cardW = Math.min(340, Math.max(240, stageRect.width - 16))
    const centerX = anchorRect.left - stageRect.left + anchorRect.width / 2
    const clampedX = Math.max(cardW / 2, Math.min(stageRect.width - cardW / 2, centerX))
    const relTop = anchorRect.top - stageRect.top
    const relBottom = anchorRect.bottom - stageRect.top
    popPos = {
      x: clampedX,
      y: placeBelow ? relBottom + 10 : relTop - 10,
      below: placeBelow,
      sourceIndex
    }
  }

  function clearPopover() {
    hoveredCite = null
    popPos = null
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

  async function saveAsDerivedKnowledge() {
    if (!effectiveToken || isBox || savingDerived) return
    savingDerived = true
    try {
      const r = await postJSON<{ ok?: boolean; shard?: string; seq?: number; error?: string }>(
        '/v1/remember',
        { fromReceipt: effectiveToken }
      )
      if (!r.ok || !r.data.shard || !r.data.seq) {
        onToast?.(r.data.error ?? 'Could not save derived memory', true)
        return
      }
      savedDerived = { shard: r.data.shard, seq: r.data.seq }
      onToast?.(`Saved derived memory → ${r.data.shard}#${r.data.seq}`)
      if (onRefresh) await onRefresh()
    } finally {
      savingDerived = false
    }
  }
</script>

<div class="xray" class:borderless>
  <!-- Single Compact OK Status Header -->
  <div class="ok-bar {verdictColor}" class:stamp-in={stampAnimate} role="status" aria-live="polite">
    <span class="ok-glyph {verdictColor}" aria-hidden="true">
      <svg viewBox="0 0 24 24" width="15" height="15">
        {#if verdictColor === 'ok'}
          <path d="M5.5 12.5l4.2 4.2L18.5 7.5" fill="none" stroke="currentColor" stroke-width="2.5" stroke-linecap="round" stroke-linejoin="round" />
        {:else if verdictColor === 'amber'}
          <path d="M12 7v5l3.5 2.2" fill="none" stroke="currentColor" stroke-width="2.2" stroke-linecap="round" />
        {:else}
          <path d="M7 7l10 10M17 7L7 17" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round" />
        {/if}
      </svg>
    </span>

    <strong class="ok-title {verdictColor}">{okHeadline}</strong>

    <span class="ok-meta mut sm" data-testid="receipt-proof-mode">
      {#if !isBox}
        {#if trust?.zkClearanceHidden || trust?.proofMode === 'zk_private'}
          <span class="ok">Private ZK</span>
        {/if}
        {#if sources.length > 0}
          {#if trust?.zkClearanceHidden || trust?.proofMode === 'zk_private'}· {/if}{sources.length} {sources.length === 1 ? 'memory' : 'memories'}
        {/if}
        {#if (activeData.citationsMined ?? 0) > 0}· Sealed{/if}
      {:else if isBox && activeData.receipt?.paidSats}
        {activeData.receipt.paidSats} sats
      {/if}
    </span>
  </div>

  {#if isBox}
    <div class="box-out-wrap">
      <div class="box-title">
        <strong>{activeData.receipt?.box || activeData.receipt?.skill || 'Tool'}</strong>
        {#if activeData.receipt?.version}<span class="mut">v{activeData.receipt.version}</span>{/if}
      </div>
      {#if activeData.receipt?.output}
        <pre class="box-out mono">{activeData.receipt.output}</pre>
      {/if}
    </div>
  {:else if activeData.receipt?.answer}
    <!-- Hero-Scale Verified Answer with Hover Floating Correlated Memory Preview -->
    <div class="answer-stage" bind:this={stageEl}>
      <p class="answer-hero" class:xray-on={xray}>
        {#each segments as seg, idx (idx)}
          {#if seg.verified}
            <button
              type="button"
              class="v-phrase"
              class:active={activeCite === seg.sourceIndex}
              onmouseenter={(e) => showPopoverForEl(e.currentTarget, seg.sourceIndex)}
              onfocus={(e) => showPopoverForEl(e.currentTarget, seg.sourceIndex)}
              onmouseleave={clearPopover}
              onblur={clearPopover}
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

      {#if segments.some((s) => s.verified)}
        <p class="hover-hint mut sm">
          Hover any highlighted phrase to inspect its correlated memory · Click to open its claims &amp; lineage
        </p>
      {/if}

      <!-- Floating Preview Card Right Beside Hovered Phrase -->
      {#if popPos && hoveredSource}
        <div
          class="mem-popover"
          class:below={popPos.below}
          role="tooltip"
          style={`left: ${popPos.x}px; top: ${popPos.y}px;`}
        >
          <div class="mp-top">
            {#if hoveredSource.origin === 'bought'}
              <span class="mp-kicker ok">BOUGHT · {hoveredSource.purchase?.sellerHandle ?? 'MARKET'}</span>
            {:else}
              <span class="mp-kicker">CORRELATED MEMORY</span>
            {/if}
            <span class="mp-state mono" class:ok={hoveredSource.settled} class:amber={!hoveredSource.settled}>
              {hoveredSource.settled ? 'Sealed ✓' : 'Local draft'}
            </span>
          </div>
          <div class="mp-head">
            <strong>{prettyMemoryName(hoveredSource.shard)}</strong>
            <span class="mut mono xs">
              #{hoveredSource.seq}
              {#if hoveredSource.rev}· v{hoveredSource.rev}{/if}
              {#if hoveredSource.branch && hoveredSource.branch !== 'main'}· {hoveredSource.branch}{/if}
            </span>
          </div>
          {#if hoveredSource.snippet}
            <p class="mp-snip">“{hoveredSource.snippet}”</p>
          {/if}
          <div class="mp-foot xs mut mono num">
            {#if hoveredSource.origin === 'bought' && hoveredSource.purchase}
              <span>{hoveredSource.purchase.hubName} · {hoveredSource.purchase.priceSats}s</span>
            {:else if hoveredSource.blockHeight}
              <span>Block #{hoveredSource.blockHeight.toLocaleString()}</span>
            {:else if hoveredSource.anchorTxid}
              <span>Seal {shortSha(hoveredSource.anchorTxid)}</span>
            {:else}
              <span>Signed locally</span>
            {/if}
            <span class="amber">Click phrase to open →</span>
          </div>
        </div>
      {/if}
    </div>
  {:else if activeData.reason}
    <p class="reason">{activeData.reason}</p>
  {/if}

  <div class="act-bar">
    {#if effectiveToken && !isBox}
      <button
        type="button"
        class="act-pri"
        disabled={exporting || activeData.ok === false || activeData.verdict === 'red'}
        onclick={() => void exportBundle()}
      >
        {exporting ? 'Exporting…' : 'Download .receipt.json'}
      </button>
    {/if}
    {#if effectiveToken && !isBox && activeData.ok !== false && activeData.verdict !== 'red'}
      {#if savedDerived}
        <button
          type="button"
          class="act-link ok"
          data-testid="verify-derived-saved-link"
          onclick={() => (onOpenMemory ?? onOpenSource)?.(savedDerived!.shard, savedDerived!.seq)}
        >
          Saved → {prettyMemoryName(savedDerived.shard)} #{savedDerived.seq}
        </button>
      {:else}
        <button
          type="button"
          class="act-sec"
          data-testid="verify-save-derived-btn"
          disabled={savingDerived}
          onclick={() => void saveAsDerivedKnowledge()}
        >
          {savingDerived ? 'Saving…' : 'Save as knowledge'}
        </button>
      {/if}
    {/if}
    {#if !isBox && segments.some((s) => s.verified)}
      <label class="xray-chk">
        <input type="checkbox" bind:checked={xray} />
        <span>Dim unverified words</span>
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
    <div class="sources" role="list" aria-label="Cited source memories">
      <div class="src-head">Correlated memories ({sources.length})</div>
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
            <span class="src-name">
              {prettyMemoryName(src.shard)}
              {#if src.origin === 'bought'}
                <span class="ok xs mono">· Bought{src.purchase?.sellerHandle ? ` (${src.purchase.sellerHandle})` : ''}</span>
              {/if}
              <span class="mut mono xs">#{src.seq}{src.rev ? ` · v${src.rev}` : ''}</span>
            </span>
            <span class="src-state" class:ok={src.settled}>{src.settled ? 'Sealed' : 'Local'} →</span>
          </div>
          {#if src.snippet}
            <p class="src-snip">{src.snippet}</p>
          {/if}
        </button>
      {/each}
    </div>
  {/if}

  <!-- Unified Calm Footer & Expandable Verification Details -->
  <div class="x-foot">
    <div class="x-foot-row">
      {#if trustChecks.length > 0}
        <span class="sm" class:ok={!hasWarnOrFail} class:amber={hasWarnOrFail && activeData.verdict !== 'red'} class:bad={activeData.verdict === 'red'}>
          {passedChecksCount}/{trustChecks.length} checks passed
        </span>
      {:else}
        <span class="sm mut">Verification summary</span>
      {/if}
      <button
        type="button"
        class="tech-btn"
        aria-expanded={showProof}
        data-testid="verify-details-toggle"
        onclick={() => (showProof = !showProof)}
      >
        {showProof ? 'Hide cryptographic proof ▾' : 'Show cryptographic proof ▸'}
      </button>
    </div>
    <p class="honesty">
      {activeData.truthNote || 'Proofs confirm recorded and unaltered — never objective truth.'}
    </p>
  </div>

  {#if showProof}
    <div class="verify-details-panel" data-testid="verify-details-panel">
      {#if effectiveToken && !isBox && historicalCheckBlocks.length > 0}
        <div class="vd-asof">
          <span class="xs mut">Re-verify receipt at historical consensus block</span>
          <label class="asof-wrap">
            <span class="xs mut">Verify as of</span>
            <select
              class="asof-sel mono"
              disabled={asOfBusy}
              value={asOfBlock === null ? 'latest' : String(asOfBlock)}
              data-testid="verify-as-of-block-select"
              onchange={(e) => {
                const v = e.currentTarget.value
                void selectAsOfBlock(v === 'latest' ? null : Number(v))
              }}
            >
              <option value="latest">Latest tip</option>
              {#each historicalCheckBlocks as bh (bh)}
                <option value={String(bh)}>Block #{bh.toLocaleString()}</option>
              {/each}
            </select>
          </label>
        </div>
      {/if}

      {#if trustChecks.length > 0}
        <section class="trust-checks" aria-label="4-point trust report" data-testid="four-point-trust">
          {#each trustChecks as item (item.id)}
            <div class="tc-row" data-status={item.status}>
              <span class="tc-ico {item.status === 'pass' ? 'ok' : item.status === 'warn' ? 'amber' : 'bad'}" aria-hidden="true">
                <svg viewBox="0 0 20 20" width="15" height="15">
                  {#if item.status === 'pass'}
                    <path d="M4.5 10.5l3.6 3.6 7.4-7.6" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" stroke-linejoin="round" />
                  {:else if item.status === 'warn'}
                    <path d="M10 4.2l6.2 11.2H3.8L10 4.2zM10 8.5v3.2M10 13.7h.01" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" />
                  {:else}
                    <path d="M5.5 5.5l9 9M14.5 5.5l-9 9" fill="none" stroke="currentColor" stroke-width="2.1" stroke-linecap="round" />
                  {/if}
                </svg>
              </span>
              <div class="tc-body">
                <strong class="tc-title">{item.title}</strong>
                <span class="tc-sum sm mut">{item.summary}</span>
              </div>
            </div>
          {/each}
        </section>
      {/if}

      {#if zkAtt}
        <section class="zk-block {zkTone}" aria-label="Zero-Knowledge Proof attestation" data-testid="receipt-zk-attestation">
          <div class="zk-top">
            <span class="zk-left">
              <span class="zk-kicker">Experimental ZK proof</span>
              <span class="mut2" aria-hidden="true">·</span>
              <span class="zk-tier mono">{zkTierLabel}</span>
            </span>
            <span class="zk-qual mono num {zkTone}">
              {zkAtt.policyAllowed ? zkAtt.trustQualifier : `Blocked · ${zkAtt.trustQualifier}`}
            </span>
          </div>
          <div class="zk-meta mono xs num">
            <span>Circuit <strong class="ink2">{zkAtt.zkCircuitId}</strong></span>
            {#if zkAtt.covenantName}
              <span class="mut2">·</span>
              <span>Covenant <strong class="ink2">{zkAtt.covenantName}</strong></span>
            {/if}
            <span class="mut2">·</span>
            <span title={zkAtt.zkProofCommit}>Commit <strong class="ink2">{shortHash(zkAtt.zkProofCommit, 10, 6)}</strong></span>
          </div>
          <p class="zk-note">{zkAtt.policyNote}</p>
        </section>
      {/if}

      <dl class="tech-kv mono">
        {#if effectiveToken}
          <dt>Proof code</dt>
          <dd>{shortHash(effectiveToken, 20, 12)}</dd>
        {/if}
        <dt>Proof mode</dt>
        <dd>{proofTypeLabel}</dd>
        {#if activeData.reason}
          <dt>Check</dt>
          <dd>{activeData.reason}</dd>
        {/if}
        {#if activeData.citationsChecked !== undefined}
          <dt>Citations</dt>
          <dd>{activeData.citationsChecked} checked · {activeData.citationsMined ?? 0} sealed</dd>
        {/if}
        {#if trust}
          <dt>RFC 9162</dt>
          <dd>Checkpoint #{trust.rfc9162LogSize} · {trust.rfc9162Verified ? 'consistency verified' : 'failed'}</dd>
          {#if trust.consensusBlockHeight}
            <dt>Consensus</dt>
            <dd>Block #{trust.consensusBlockHeight.toLocaleString()}{trust.verifiedAsOfBlock ? ` · checked as of #${trust.verifiedAsOfBlock.toLocaleString()}` : ''}</dd>
          {/if}
          <dt>Key epoch</dt>
          <dd>Epoch #{trust.keyEpoch} · {trust.keyStatus}{trust.quorumLabel ? ` · ${trust.quorumLabel}` : ''}</dd>
          <dt>Clearance</dt>
          <dd>
            {trust.zkClearanceHidden
              ? 'Hidden via Zero-Knowledge proof · satisfied'
              : `${clearanceTierForLevel(trust.clearanceRequired).label} (L${trust.clearanceRequired}) · ${trust.clearanceSatisfied ? 'respected' : 'blocked'}`}
          </dd>
          {#if trust.automatonState}
            <dt>Automaton</dt>
            <dd>{trust.automatonState}</dd>
          {/if}
          {#if trust.combinedPolicyHash}
            <dt>Policy hash</dt>
            <dd>{shortHash(trust.combinedPolicyHash, 14, 8)}</dd>
          {/if}
          <dt>Envelope</dt>
          <dd>{trust.envelopeScheme}</dd>
          {#if trust.premiseAncestorsVerified > 0}
            <dt>Lineage</dt>
            <dd>{trust.premiseAncestorsVerified} source {trust.premiseAncestorsVerified === 1 ? 'ancestor' : 'ancestors'} verified</dd>
          {/if}
        {/if}
        {#if zkAtt}
          <dt>ZK Scheme</dt>
          <dd>{zkAtt.zkScheme} · {zkAtt.zkCircuitId}</dd>
          <dt>ZK Commit</dt>
          <dd>{shortHash(zkAtt.zkProofCommit, 16, 10)}</dd>
          <dt>ZK Audit</dt>
          <dd>{zkAtt.trustQualifier}</dd>
        {/if}
        {#if activeData.receipt?.inputSha256}
          <dt>Input hash</dt>
          <dd>{shortHash(activeData.receipt.inputSha256, 14, 8)}</dd>
        {/if}
        {#if activeData.receipt?.outputSha256}
          <dt>Output hash</dt>
          <dd>{shortHash(activeData.receipt.outputSha256, 14, 8)}</dd>
        {/if}
        {#if activeData.receipt?.paymentTxId}
          <dt>Payment TX</dt>
          <dd>{shortHash(activeData.receipt.paymentTxId, 14, 8)}</dd>
        {/if}
      </dl>
    </div>
  {/if}
</div>

<style>
  .xray {
    display: flex;
    flex-direction: column;
    gap: 1.1rem;
    padding: 1.25rem;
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

  /* Compact Single Green OK Indicator */
  .ok-bar {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    padding-bottom: 0.8rem;
    border-bottom: 1px solid var(--line);
  }
  .ok-bar.stamp-in {
    animation: pop 220ms var(--ease);
  }
  @keyframes pop {
    0% {
      opacity: 0;
      transform: translateY(2px);
    }
    100% {
      opacity: 1;
      transform: translateY(0);
    }
  }
  .ok-glyph {
    width: 26px;
    height: 26px;
    border-radius: 50%;
    display: grid;
    place-items: center;
    flex-shrink: 0;
  }
  .ok-glyph.ok {
    background: var(--ok-soft-hi);
    border: 1.5px solid var(--ok);
    color: var(--ok);
  }
  .ok-glyph.amber {
    background: var(--amber-soft);
    border: 1.5px solid var(--amber);
    color: var(--amber);
  }
  .ok-glyph.bad {
    background: var(--bad-soft);
    border: 1.5px solid var(--bad);
    color: var(--bad);
  }
  .ok-title {
    font-size: 14.5px;
    font-weight: 600;
    letter-spacing: -0.01em;
  }
  .ok-title.ok {
    color: var(--ok);
  }
  .ok-title.amber {
    color: var(--amber);
  }
  .ok-title.bad {
    color: var(--bad);
  }
  .ok-meta {
    margin-left: auto;
  }

  /* Hero Grounded Answer Text + Floating Hover Popover */
  .answer-stage {
    position: relative;
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
    padding: 0.25rem 0 0.2rem;
  }
  .answer-hero {
    margin: 0;
    font-size: 1.28rem;
    font-weight: 450;
    line-height: 1.66;
    letter-spacing: -0.012em;
    color: var(--ink);
  }
  .v-phrase {
    display: inline;
    text-align: left;
    background: transparent;
    border: 0;
    border-radius: 3px;
    color: var(--ink);
    font: inherit;
    padding: 0.02rem 0.1rem;
    cursor: pointer;
    box-decoration-break: clone;
    -webkit-box-decoration-break: clone;
    text-decoration: underline;
    text-decoration-color: var(--amber-line);
    text-underline-offset: 4px;
    text-decoration-thickness: 1.5px;
    transition: background-color 140ms var(--ease), text-decoration-color 140ms var(--ease), color 140ms var(--ease);
  }
  .v-phrase:hover,
  .v-phrase:focus-visible,
  .v-phrase.active {
    background: var(--amber-soft-hi);
    text-decoration-color: var(--amber);
    outline: none;
  }
  .ai-glue {
    transition: opacity 180ms var(--ease);
  }
  .answer-hero.xray-on .ai-glue {
    opacity: 0.22;
  }
  .hover-hint {
    margin: 0;
    font-size: 12px;
    color: var(--mut2);
  }

  /* Floating Correlated Memory Preview Card */
  .mem-popover {
    position: absolute;
    z-index: 40;
    width: min(340px, calc(100% - 8px));
    transform: translate(-50%, -100%);
    pointer-events: none;
    background: var(--popover-bg);
    border: 1px solid var(--amber-line);
    border-radius: 10px;
    padding: 0.72rem 0.85rem;
    box-shadow: var(--shadow-pop);
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
    animation: pop 130ms var(--ease);
  }
  .mem-popover.below {
    transform: translate(-50%, 0);
  }
  .mp-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .mp-kicker {
    font-size: 10px;
    font-weight: 700;
    letter-spacing: 0.07em;
    color: var(--mut);
  }
  .mp-kicker.ok {
    color: var(--ok);
  }
  .mp-state {
    font-size: 11px;
    font-weight: 600;
  }
  .mp-head {
    display: flex;
    align-items: baseline;
    gap: 0.4rem;
    flex-wrap: wrap;
    font-size: 13.5px;
    color: var(--ink);
  }
  .mp-snip {
    margin: 0;
    font-size: 12.5px;
    line-height: 1.5;
    color: var(--ink2);
  }
  .mp-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding-top: 0.35rem;
    border-top: 1px solid var(--line);
  }

  .reason {
    margin: 0;
    color: var(--ink2);
    font-size: var(--text-body);
  }

  /* 4-Point Plain-English Trust Check (hairline rows, zero nested cards) */
  .trust-checks {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
  }
  .tc-row {
    display: grid;
    grid-template-columns: 18px minmax(0, 1fr);
    gap: 0.6rem;
    align-items: start;
    padding: 0.56rem 0.1rem;
    border-bottom: 1px solid var(--line);
  }
  .tc-ico {
    display: inline-flex;
    align-items: center;
    justify-content: center;
    margin-top: 2px;
  }
  .tc-body {
    display: flex;
    flex-direction: column;
    gap: 0.1rem;
    min-width: 0;
  }
  .tc-title {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
    line-height: 1.3;
  }
  .tc-sum {
    line-height: 1.42;
  }

  .act-bar {
    display: flex;
    align-items: center;
    gap: 0.85rem;
    flex-wrap: wrap;
  }
  .act-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 0.38rem 0.82rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .act-pri:disabled {
    opacity: 0.45;
  }
  .act-sec {
    background: transparent;
    color: var(--ink);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.36rem 0.78rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .act-sec:hover:not(:disabled) {
    border-color: var(--amber);
    color: var(--amber);
  }
  .act-sec:disabled {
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
  .asof-wrap {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
  }
  .asof-sel {
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.22rem 0.45rem;
    color: var(--ink);
    font-size: 12px;
    cursor: pointer;
    outline: none;
  }
  .asof-sel:focus-visible {
    border-color: var(--amber);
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
  .act-link.ok {
    color: var(--ok);
    font-weight: 500;
  }

  .sources {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    padding-top: 0.7rem;
    border-top: 1px solid var(--line);
  }
  .src-head {
    font-size: 12px;
    color: var(--mut);
    margin-bottom: 0.12rem;
  }
  .src-row {
    width: 100%;
    text-align: left;
    background: none;
    border: 1px solid transparent;
    border-radius: 8px;
    padding: 0.48rem 0.65rem;
    color: inherit;
    cursor: pointer;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .src-row:hover,
  .src-row.glow {
    background: var(--bg-deep);
    border-color: var(--amber-line);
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
    display: inline-flex;
    align-items: baseline;
    gap: 0.35rem;
  }
  .src-state {
    color: var(--mut);
  }
  .src-state.ok {
    color: var(--ok);
  }
  .src-snip {
    margin: 0.2rem 0 0;
    font-size: 12.5px;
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
    flex-direction: column;
    gap: 0.38rem;
    padding-top: 0.65rem;
    border-top: 1px solid var(--line);
  }
  .x-foot-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .honesty {
    margin: 0;
    font-size: var(--text-xs);
    line-height: 1.45;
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
    font-size: 12.5px;
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
    word-break: break-all;
  }
  .zk-block {
    display: flex;
    flex-direction: column;
    gap: 0.36rem;
    padding: 0.72rem 0.2rem;
    border-top: 1px solid var(--line);
    border-bottom: 1px solid var(--line);
  }
  .zk-block.bad {
    border-top-color: var(--bad-line);
    border-bottom-color: var(--bad-line);
  }
  .zk-top {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.45rem 0.75rem;
    flex-wrap: wrap;
  }
  .zk-left {
    display: inline-flex;
    align-items: baseline;
    gap: 0.4rem;
    flex-wrap: wrap;
  }
  .zk-kicker {
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.06em;
    color: var(--mut);
  }
  .zk-tier {
    font-size: 12px;
    font-weight: 600;
    color: var(--ink);
  }
  .zk-qual {
    font-size: 11.5px;
    font-weight: 600;
  }
  .zk-meta {
    display: flex;
    align-items: center;
    gap: 0.42rem;
    flex-wrap: wrap;
    color: var(--mut);
  }
  .zk-note {
    margin: 0;
    font-size: 12.5px;
    line-height: 1.48;
    color: var(--ink2);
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
  .xf-left {
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 0.4rem;
  }
  .verify-details-panel {
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
    padding-top: 0.35rem;
  }
  .vd-asof {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.5rem;
    padding: 0.55rem 0.75rem;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
  }
  .ink2 {
    color: var(--ink2);
    font-weight: 500;
  }
</style>
