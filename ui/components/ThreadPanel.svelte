<script lang="ts">
  import type {
    BoxCatalogItem,
    FeedFragment,
    RepoBlob,
    RepoCommit,
    RepoTreeEntry,
    State,
    ThreadNode,
    VerifyReceiptPayload
  } from '../lib/types'
  import {
    connectionsForFact,
    describeFact,
    humanFreshness,
    humanUsageRights,
    isInternalToolRecord,
    peerDisplayName,
    proofsForSeal,
    receiptKey,
    sealsForProof,
    trustLabelForPeer,
    type SealRecord
  } from '../lib/graph'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import { agoMs, agoUnix, decodeInline, firstLine, fmtBytes, fmtSats, prettyMemoryName, shortHash, shortSha } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    s: State
    seals: SealRecord[]
    node: ThreadNode
    canBack: boolean
    marketEnabled: boolean
    externalVerify: { data: VerifyReceiptPayload; token: string; url: string } | null
    activeBox: BoxCatalogItem | null
    proving: boolean
    anchoring: boolean
    onBack: () => void
    onNavigate: (next: ThreadNode) => void
    onProveFact: (f: FeedFragment) => Promise<void>
    onAnchorShard: (shard: string) => Promise<void>
    onForgetFact: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    seals,
    node,
    canBack,
    marketEnabled,
    externalVerify,
    activeBox,
    proving,
    anchoring,
    onBack,
    onNavigate,
    onProveFact,
    onAnchorShard,
    onForgetFact,
    onRefresh,
    onToast
  }: Props = $props()

  let verifyPayload = $state<VerifyReceiptPayload | null>(null)
  let verifyLoading = $state(false)

  let showTech = $state(false)
  let showFiles = $state(false)
  let repoLoading = $state(false)
  let repoEntries = $state<RepoTreeEntry[]>([])
  let repoBlobs = $state<Record<string, RepoBlob>>({})
  let repoCommits = $state<RepoCommit[]>([])
  let activeFilePath = $state<string | null>(null)
  let editingFile = $state(false)
  let fileDraft = $state('')
  let fileBusy = $state(false)

  // Publish private memory to Market right from the preview card
  let publishOpen = $state(false)
  let publishPrice = $state('50')
  let publishTopic = $state('')
  let publishBusy = $state(false)

  // Buyer match scrub preview
  let claimDraft = $state('')
  let claimVerdict = $state('clean')
  let claimRedactions = $state(0)
  let claimBusy = $state(false)

  // Offer to an open buyer request
  let replyText = $state('')
  let replyPrice = $state('50')
  let replyBusy = $state(false)

  // Tool runner
  let boxInput = $state('{"age": 42}')
  let boxBusy = $state(false)
  let boxErr = $state('')
  let boxReceipt = $state<{ data: VerifyReceiptPayload; token: string } | null>(null)

  const activeFact = $derived(
    node?.kind === 'fact' ? (s.feed ?? []).find((f) => f.shard === node.shard && f.seq === node.seq) ?? null : null
  )
  const activeSeal = $derived(node?.kind === 'seal' ? seals.find((b) => b.key === node.key) ?? null : null)
  const activeReceipt = $derived(
    node?.kind === 'proof' ? (s.receipts?.list ?? []).find((r) => receiptKey(r) === node.key) ?? null : null
  )
  const activeClaim = $derived(
    node?.kind === 'market' && node.sub === 'claim'
      ? (s.claimable ?? []).find((c) => (c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`) === node.id) ?? null
      : null
  )
  const activeWant = $derived(
    node?.kind === 'market' && node.sub === 'want' ? (s.net.unmatchedWants ?? []).find((w) => w.wantId === node.id) ?? null : null
  )
  const activeListing = $derived(
    node?.kind === 'market' && node.sub === 'listing' ? (s.market ?? []).find((m) => m.shard === node.id) ?? null : null
  )
  const activeBounty = $derived(
    node?.kind === 'market' && node.sub === 'bounty'
      ? (s.automation?.standingOrders ?? []).find((o) => o.orderId === node.id) ?? null
      : null
  )
  const activeDeal = $derived(
    node?.kind === 'market' && node.sub === 'deal' ? (s.automation?.deals ?? []).find((d) => d.op === node.id) ?? null : null
  )
  const activePeer = $derived(
    node?.kind === 'market' && node.sub === 'peer' ? (s.net.peers ?? []).find((p) => p.pub === node.id) ?? null : null
  )

  const factLinks = $derived(activeFact ? connectionsForFact(s, activeFact, seals) : null)
  const sealProofs = $derived(activeSeal ? proofsForSeal(s, activeSeal) : [])
  const proofSeals = $derived(activeReceipt ? sealsForProof(s, activeReceipt, seals) : [])
  const listingLocalFacts = $derived(
    activeListing ? (s.feed ?? []).filter((f) => f.shard === activeListing.shard && !isInternalToolRecord(f)).slice(0, 4) : []
  )

  $effect(() => {
    const n = node
    showTech = false
    showFiles = false
    activeFilePath = null
    editingFile = false
    publishOpen = false
    replyText = ''
    verifyPayload = null
    verifyLoading = false
    if (n?.kind === 'fact' && activeFact) {
      publishTopic = activeFact.shard.replace(/^capsules\//, '')
      if (factLinks?.matches[0]) {
        claimDraft = factLinks.matches[0].scrubbedPreview || factLinks.matches[0].rawPreview
        claimVerdict = factLinks.matches[0].verdict
        claimRedactions = factLinks.matches[0].redactions
      }
    }
    if (n?.kind === 'market' && n.sub === 'claim' && activeClaim) {
      claimDraft = activeClaim.scrubbedPreview || activeClaim.rawPreview
      claimVerdict = activeClaim.verdict
      claimRedactions = activeClaim.redactions
    }
    if (n?.kind === 'market' && n.sub === 'want' && activeWant) {
      replyPrice = String(Math.max(1, Math.min(activeWant.maxSats, 50)))
    }
    if (n?.kind === 'proof') {
      const tok = n.token || activeReceipt?.token
      const url = activeReceipt?.url || (tok ? `/v1/verify/${encodeURIComponent(tok)}` : '')
      if (url && !(externalVerify && (externalVerify.token === tok || n.key === '__external__'))) {
        verifyLoading = true
        void fetch(url, { headers: { accept: 'application/json' } })
          .then((r) => (r.ok ? r.json() : null))
          .then((j) => {
            if (j) verifyPayload = j as VerifyReceiptPayload
          })
          .finally(() => (verifyLoading = false))
      }
    }
  })

  async function loadNotebookFiles(repo: string) {
    repoLoading = true
    try {
      const r = await fetch(`/v1/memories/${encodeURIComponent(repo)}`)
      if (!r.ok) return
      const data = (await r.json()) as {
        commits?: RepoCommit[]
        tree?: { entries?: RepoTreeEntry[] }
        blobs?: Record<string, RepoBlob>
      }
      repoCommits = data.commits ?? []
      repoEntries = data.tree?.entries ?? []
      repoBlobs = data.blobs ?? {}
    } finally {
      repoLoading = false
    }
  }

  async function toggleFiles(repo: string) {
    showFiles = !showFiles
    if (showFiles) await loadNotebookFiles(repo)
  }

  async function saveFileEdit(repo: string) {
    if (!activeFilePath || fileBusy) return
    fileBusy = true
    try {
      const r = await fetch(`/v1/memories/${encodeURIComponent(repo)}/file`, {
        method: 'PUT',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ path: activeFilePath, text: fileDraft, branch: 'main', commitMessage: `Update ${activeFilePath}` })
      })
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Could not save file', true)
        return
      }
      editingFile = false
      onToast(`Saved ${activeFilePath}`)
      await loadNotebookFiles(repo)
      await onRefresh()
    } finally {
      fileBusy = false
    }
  }

  async function exportCapsule(repo: string) {
    const url = `/v1/memories/${encodeURIComponent(repo)}/capsule?branch=main&download=1`
    const r = await operatorFetch('GET', url, undefined, `Export ${repo}.nkt`)
    if (!r || !r.ok) {
      onToast('Export failed', true)
      return
    }
    const blob = await r.blob()
    const a = document.createElement('a')
    a.href = URL.createObjectURL(blob)
    a.download = `${repo}.nkt`
    a.click()
    URL.revokeObjectURL(a.href)
    onToast(`Exported ${repo}.nkt`)
  }

  async function publishFactToMarket(f: FeedFragment) {
    if (publishBusy) return
    publishBusy = true
    try {
      const priceSats = Math.max(1, parseInt(publishPrice, 10) || 50)
      const dom = publishTopic.trim().replace(/^#/, '') || f.shard || 'general'
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
        memory: f.shard,
        domains: [dom],
        priceSats,
        description: firstLine(describeFact(f).title, 120)
      })
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? `Could not publish (${r.status})`, true)
        return
      }
      publishOpen = false
      onToast(`Published to Market (${priceSats} sats)`)
      await onRefresh()
    } finally {
      publishBusy = false
    }
  }

  async function recheckPrivacy() {
    if (!claimDraft.trim()) return
    claimBusy = true
    try {
      const r = await operatorJSON<{ verdict: string; sanitizedText?: string; redactions?: number }>(
        'POST',
        '/v1/market/claim-preview',
        { text: claimDraft },
        'Check privacy scrub'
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

  async function fulfillMatch(match: { domain: string; matchShard: string; question: string; rewardSats: number }) {
    if (claimBusy || claimVerdict === 'blocked' || !claimDraft.trim()) return
    claimBusy = true
    try {
      const price = Math.max(1, Math.floor(match.rewardSats || 50))
      const r = await operatorJSON(
        'POST',
        '/v1/tools/sellCapsule',
        {
          text: claimDraft.trim(),
          domains: [match.domain || match.matchShard || 'general'],
          priceSats: price,
          description: match.question.slice(0, 140)
        },
        `Share scrubbed answer for +${fmtSats(price)} sats`
      )
      if (!r) return
      if (!r.ok) {
        onToast(r.data.error ?? 'Could not share offer', true)
        return
      }
      onToast(`Shared scrubbed answer (+${fmtSats(price)} sats)`)
      await onRefresh()
    } finally {
      claimBusy = false
    }
  }

  async function offerForWant() {
    if (!activeWant || !replyText.trim() || replyBusy) return
    replyBusy = true
    try {
      const priceSats = Math.max(1, parseInt(replyPrice, 10) || 50)
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/tools/sellCapsule', {
        memory: activeWant.domain || 'general',
        text: replyText.trim(),
        domains: [activeWant.domain || 'general'],
        priceSats,
        description: firstLine(replyText.trim(), 120)
      })
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? 'Offer failed', true)
        return
      }
      replyText = ''
      onToast(`Listed answer for ${priceSats} sats`)
      await onRefresh()
    } finally {
      replyBusy = false
    }
  }

  async function toggleListing(shard: string, active: boolean) {
    const r = await operatorFetch('PATCH', `/v1/market/listings/${encodeURIComponent(shard)}`, { active }, 'Update listing')
    if (r && r.ok) {
      onToast(active ? 'Listing live on Market' : 'Listing paused')
      await onRefresh()
    }
  }

  async function removeListing(shard: string) {
    const r = await operatorFetch('DELETE', `/v1/market/listings/${encodeURIComponent(shard)}`, undefined, 'Remove listing')
    if (r && r.ok) {
      onToast('Removed from Market')
      await onRefresh()
    }
  }

  async function toggleBounty(orderId: string, paused: boolean) {
    const r = await operatorFetch('POST', `/v1/market/standing/${encodeURIComponent(orderId)}/steer`, { paused }, 'Update request')
    if (r && r.ok) {
      onToast(paused ? 'Request paused' : 'Request resumed')
      await onRefresh()
    }
  }

  async function cancelBounty(orderId: string) {
    const r = await operatorFetch('DELETE', `/v1/market/standing/${encodeURIComponent(orderId)}`, undefined, 'Cancel request')
    if (r && r.ok) {
      onToast('Request cancelled')
      await onRefresh()
    }
  }

  async function runBox(b: BoxCatalogItem) {
    if (boxBusy) return
    boxErr = ''
    boxReceipt = null
    let parsed: unknown
    try {
      parsed = JSON.parse(boxInput)
    } catch {
      boxErr = 'Input must be valid JSON (0 sats spent).'
      return
    }
    boxBusy = true
    try {
      const r = await postJSON<{
        box?: string
        version?: string
        commitHash?: string
        paymentTxId?: string
        paidSats?: number
        output?: string
        receiptToken?: string
        error?: string
        reason?: string
      }>('/v1/boxes/invoke', { box: b.name, version: b.version, input: parsed })
      if (!r.ok) {
        boxErr = r.data.reason || r.data.error || `Rejected (${r.status})`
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
            box: r.data.box ?? b.name,
            version: r.data.version ?? b.version,
            commitHash: r.data.commitHash ?? b.commitHash,
            paymentTxId: r.data.paymentTxId,
            paidSats: r.data.paidSats ?? b.callPriceSats,
            output: r.data.output
          }
        }
      }
      await onRefresh()
    } finally {
      boxBusy = false
    }
  }

  function jumpToShardFact(shard: string, seq?: number) {
    const list = s.feed ?? []
    const exact = seq ? list.find((f) => f.shard === shard && f.seq === seq) : null
    const hit = exact ?? list.find((f) => f.shard === shard)
    if (hit) onNavigate({ kind: 'fact', shard: hit.shard, seq: hit.seq })
  }

  function explorerUrl(txid: string): string {
    if (!txid) return ''
    if (s.network === 'main' || s.network === 'mainnet') return `https://whatsonchain.com/tx/${txid}`
    if (s.network === 'testnet' || s.network === 'test') return `https://test.whatsonchain.com/tx/${txid}`
    return ''
  }

  const activeFileEntry = $derived(repoEntries.find((e) => e.path === activeFilePath) ?? null)
  const activeFileText = $derived(activeFileEntry && repoBlobs[activeFileEntry.blobHash] ? decodeInline(repoBlobs[activeFileEntry.blobHash].inline) : '')
</script>

<aside class="ext-pane" aria-label="External and market view">
  {#if canBack}
    <button type="button" class="back-btn" onclick={onBack}>← Back</button>
  {/if}

  {#if activeBox}
    <div class="sec-block">
      <div class="pane-lbl">Pay-per-call tool</div>
      <h2>{activeBox.name}</h2>
      <p class="mut sm">v{activeBox.version} · {fmtSats(activeBox.callPriceSats)} sats per run · invalid input rejected at 0 sats</p>
      <textarea rows="4" class="ta mono" bind:value={boxInput} placeholder="JSON input"></textarea>
      {#if boxErr}<p class="bad sm">{boxErr}</p>{/if}
      <div class="act-row">
        <button type="button" class="btn-pri" disabled={boxBusy} onclick={() => void runBox(activeBox)}>
          {boxBusy ? 'Running…' : `Run (${fmtSats(activeBox.callPriceSats)} sats)`}
        </button>
      </div>
      {#if boxReceipt}
        <ReceiptXRay data={boxReceipt.data} token={boxReceipt.token} borderless stampAnimate {onToast} />
      {/if}
    </div>
  {:else if activeFact && factLinks}
    <!-- RIGHT HALF FOR A MEMORY = WHAT THE MARKET & AUDITORS SEE (Zero repeating the memory text!) -->
    {#if marketEnabled}
      <div class="sec-block">
        <div class="pane-lbl">What the Market sees</div>

        {#if factLinks.listing}
          {@const lst = factLinks.listing}
          <div class="mkt-card live">
            <div class="mc-head">
              <div class="mc-title-wrap">
                <span class="mc-dot" class:ok={lst.active}></span>
                <strong>{prettyMemoryName(lst.shard)}</strong>
              </div>
              <span class="mc-price num">{lst.offers || `${fmtSats(lst.priceSats ?? 0)} sats`}</span>
            </div>

            <div class="mc-meta">
              {#if lst.grade}<span>Grade {lst.grade}</span>{/if}
              <span>{lst.records} {lst.records === 1 ? 'record' : 'records'}</span>
              {#if lst.unitCount && lst.unitCount > 0}<span>{lst.unitCount} units</span>{/if}
              <span>{humanFreshness(lst.freshnessClass)}</span>
              <span>{humanUsageRights(lst.usageRights)}</span>
            </div>

            {#if lst.domains?.length}
              <div class="mc-tags">
                {#each lst.domains as dom}
                  <span>#{dom}</span>
                {/each}
              </div>
            {/if}

            <div class="mc-shield">
              Plaintext stays locked until paid · verified sealed fingerprint exposed
            </div>

            <div class="mc-foot">
              <span class="mut sm num">
                {lst.active ? 'Visible to buyers' : 'Paused'}
                {#if lst.works > 0} · {lst.works} {lst.works === 1 ? 'sale' : 'sales'} (+{fmtSats(lst.earned)} sats){/if}
              </span>
              <div class="mc-acts">
                <button type="button" class="inline-btn" onclick={() => void toggleListing(lst.shard, !lst.active)}>
                  {lst.active ? 'Pause' : 'Resume'}
                </button>
                <button type="button" class="danger-link" onclick={() => void removeListing(lst.shard)}>Unlist</button>
              </div>
            </div>
          </div>
        {:else}
          <div class="mkt-card private">
            <div class="mc-head">
              <div class="mc-title-wrap">
                <span class="mc-dot"></span>
                <strong>Hidden from Market</strong>
              </div>
              <span class="mut sm">0 bytes exposed</span>
            </div>
            <p class="mc-note">
              Only your machine can read this. If you publish <strong>{prettyMemoryName(activeFact.shard)}</strong>, buyers only see its topic, record count ({factLinks.repoRecordCount}), seal proof, and price until paid.
            </p>

            {#if publishOpen}
              <form
                class="pub-form"
                onsubmit={(e) => {
                  e.preventDefault()
                  void publishFactToMarket(activeFact)
                }}
              >
                <input type="text" class="in-sm" bind:value={publishTopic} placeholder="Topic (e.g. ops)" />
                <input type="number" min="1" class="in-num" bind:value={publishPrice} aria-label="Price in sats" />
                <span class="mut sm">sats</span>
                <button type="submit" class="btn-pri sm" disabled={publishBusy}>{publishBusy ? '…' : 'Publish'}</button>
              </form>
            {:else}
              <button type="button" class="btn-ghost sm" onclick={() => (publishOpen = true)}>
                Preview &amp; offer on Market
              </button>
            {/if}
          </div>
        {/if}

        {#if factLinks.matches.length > 0}
          {@const m = factLinks.matches[0]}
          <div class="match-box">
            <div class="mb-top">
              <strong class="ok">Buyer asking for this</strong>
              <span class="ok num sm">+{fmtSats(m.rewardSats || 50)} sats</span>
            </div>
            <p class="mb-q">{m.question}</p>
            <div class="cg-lbl">Scrubbed preview buyer receives</div>
            <textarea class="ta" rows="3" bind:value={claimDraft} onblur={() => void recheckPrivacy()}></textarea>
            <div class="act-row">
              <button type="button" class="btn-pri sm" disabled={claimBusy || claimVerdict === 'blocked'} onclick={() => void fulfillMatch(m)}>
                {claimBusy ? 'Sharing…' : 'Share scrubbed answer'}
              </button>
              <span class="mut sm">{claimRedactions > 0 ? `${claimRedactions} private items removed` : 'Clean'}</span>
            </div>
          </div>
        {/if}
      </div>
    {/if}

    <div class="sec-block lined">
      <div class="pane-lbl">What an auditor sees</div>

      {#if factLinks.writtenBy || factLinks.recalledBy.length > 0}
        <div class="audit-row">
          <span class="mut">AI trace</span>
          <span>
            {#if factLinks.writtenBy}Saved by <strong>{factLinks.writtenBy}</strong>{/if}
            {#if factLinks.writtenBy && factLinks.recalledBy.length > 0} · {/if}
            {#if factLinks.recalledBy.length > 0}Used by <strong>{factLinks.recalledBy.join(', ')}</strong>{/if}
          </span>
        </div>
      {/if}

      {#if factLinks.seal}
        <button type="button" class="conn-link" onclick={() => onNavigate({ kind: 'seal', key: factLinks.seal!.key })}>
          <span class="cdot" class:ok={factLinks.seal.settled} class:amber={!factLinks.seal.settled}></span>
          <span class="cl-main">
            {factLinks.seal.settled ? 'Sealed in time' : 'Sealing now'}
            <span class="mut"> · {factLinks.seal.count} {factLinks.seal.count === 1 ? 'item' : 'items'} in batch</span>
          </span>
          <span class="cl-arr">→</span>
        </button>
      {:else}
        <div class="conn-plain">
          <span class="cdot"></span>
          <span class="cl-main mut">Waiting for 20s seal</span>
          <button type="button" class="inline-btn" disabled={anchoring} onclick={() => void onAnchorShard(activeFact.shard)}>
            {anchoring ? 'Sealing…' : 'Seal now'}
          </button>
        </div>
      {/if}

      {#if factLinks.proofs.length > 0}
        {#each factLinks.proofs.slice(0, 3) as r (receiptKey(r))}
          <button
            type="button"
            class="conn-link"
            onclick={() => onNavigate({ kind: 'proof', key: receiptKey(r), token: r.token })}
          >
            <span class="cdot" class:ok={r.verdict === 'green' || r.anchored} class:amber={r.verdict !== 'red' && !r.anchored} class:bad={r.verdict === 'red'}></span>
            <span class="cl-main">Proof card · {r.anchored ? 'Verified' : 'Signed'}</span>
            <span class="cl-arr">→</span>
          </button>
        {/each}
      {/if}

      <div class="act-row">
        <button type="button" class="btn-pri sm" disabled={proving} onclick={() => void onProveFact(activeFact)}>
          {proving ? 'Creating proof…' : 'Create proof file'}
        </button>
      </div>
    </div>

    <div class="foot-links">
      <button type="button" class="foot-btn" onclick={() => void toggleFiles(activeFact.shard)}>
        {showFiles ? 'Hide files ▾' : 'Files & history ▸'}
      </button>
      <button type="button" class="foot-btn" onclick={() => (showTech = !showTech)}>
        {showTech ? 'Hide details ▾' : 'Technical details ▸'}
      </button>
    </div>

    {#if showFiles}
      <div class="sub-box">
        {#if repoLoading}
          <p class="mut sm">Loading…</p>
        {:else if activeFileEntry}
          <div class="sb-top">
            <button type="button" class="foot-btn" onclick={() => { activeFilePath = null; editingFile = false }}>← All files</button>
            {#if !editingFile}
              <button type="button" class="foot-btn accent" onclick={() => { fileDraft = activeFileText; editingFile = true }}>Edit</button>
            {/if}
          </div>
          {#if editingFile}
            <textarea rows="7" class="ta mono" bind:value={fileDraft}></textarea>
            <div class="act-row">
              <button type="button" class="btn-pri sm" disabled={fileBusy} onclick={() => void saveFileEdit(activeFact.shard)}>
                {fileBusy ? 'Saving…' : 'Save'}
              </button>
              <button type="button" class="btn-ghost sm" onclick={() => (editingFile = false)}>Cancel</button>
            </div>
          {:else}
            <pre class="file-pre mono">{activeFileText || '(Binary content)'}</pre>
          {/if}
        {:else}
          <div class="sb-top">
            <span class="mut sm">{repoEntries.length} files · {repoCommits.length} revisions</span>
            <button type="button" class="foot-btn accent" onclick={() => void exportCapsule(activeFact.shard)}>Export .nkt</button>
          </div>
          {#each repoEntries.slice(0, 10) as e (e.path)}
            <button type="button" class="conn-link" onclick={() => (activeFilePath = e.path)}>
              <span class="cl-main mono sm">{e.path}</span>
              <span class="mut sm num">{fmtBytes(e.size)}</span>
            </button>
          {/each}
        {/if}
      </div>
    {/if}

    {#if showTech}
      <div class="sub-box">
        <dl class="tech-kv mono">
          <dt>Notebook</dt><dd>{activeFact.shard} #{activeFact.seq}</dd>
          {#if activeFact.commitHash}<dt>Commit</dt><dd>{shortSha(activeFact.commitHash)}</dd>{/if}
          {#if activeFact.anchorTxid}<dt>Transaction</dt><dd>{shortHash(activeFact.anchorTxid, 14, 8)}</dd>{/if}
          {#if activeFact.blockHeight}<dt>Block</dt><dd>{activeFact.blockHeight}</dd>{/if}
        </dl>
        <button type="button" class="danger-link" onclick={() => onForgetFact(activeFact.shard, activeFact.seq)}>
          Forget local copy
        </button>
      </div>
    {/if}
  {:else if activeSeal}
    <div class="sec-block">
      <div class="pane-lbl">Public time-stamp lock</div>
      <h2>{prettyMemoryName(activeSeal.repo)}</h2>
      <p class="mut sm">
        {activeSeal.settled ? 'Confirmed in time' : 'Sealing on network'} · {activeSeal.count} {activeSeal.count === 1 ? 'item' : 'items'}
        {#if activeSeal.createdAt} · {agoUnix(activeSeal.createdAt)} ago{/if}
      </p>
      <p class="mc-note">Only the cryptographic fingerprint is public. Plaintext never leaves your machine.</p>
    </div>

    {#if activeSeal.facts.length > 0 || sealProofs.length > 0}
      <div class="sec-block lined">
        {#if activeSeal.facts.length > 0}
          <div class="pane-lbl">Locked memories ({activeSeal.facts.length})</div>
          {#each activeSeal.facts as f (`${f.shard}#${f.seq}`)}
            <button type="button" class="conn-link" onclick={() => onNavigate({ kind: 'fact', shard: f.shard, seq: f.seq })}>
              <span class="cdot ok"></span>
              <span class="cl-main">{firstLine(describeFact(f).title, 76)}</span>
              <span class="cl-arr">→</span>
            </button>
          {/each}
        {/if}

        {#if sealProofs.length > 0}
          <div class="pane-lbl" style="margin-top:0.4rem;">Backed proofs ({sealProofs.length})</div>
          {#each sealProofs.slice(0, 5) as r (receiptKey(r))}
            <button type="button" class="conn-link" onclick={() => onNavigate({ kind: 'proof', key: receiptKey(r), token: r.token })}>
              <span class="cdot ok"></span>
              <span class="cl-main">{firstLine(r.answer || 'Verified proof', 68)}</span>
              <span class="cl-arr">→</span>
            </button>
          {/each}
        {/if}
      </div>
    {/if}

    <div class="foot-links">
      <button type="button" class="foot-btn" onclick={() => (showTech = !showTech)}>
        {showTech ? 'Hide details ▾' : 'Technical details ▸'}
      </button>
      {#if explorerUrl(activeSeal.txid)}
        <a class="foot-btn accent" href={explorerUrl(activeSeal.txid)} target="_blank" rel="noreferrer">View on explorer ↗</a>
      {/if}
    </div>

    {#if showTech}
      <div class="sub-box">
        <dl class="tech-kv mono">
          {#if activeSeal.txid}<dt>Transaction</dt><dd>{shortHash(activeSeal.txid, 14, 8)}</dd>{/if}
          {#if activeSeal.blockHeight > 0}<dt>Block</dt><dd>{activeSeal.blockHeight}</dd>{/if}
          {#if activeSeal.merkleRoot}<dt>Merkle root</dt><dd>{shortHash(activeSeal.merkleRoot, 14, 8)}</dd>{/if}
        </dl>
      </div>
    {/if}
  {:else if node?.kind === 'proof'}
    {@const resolvedVerify = externalVerify && (node.key === '__external__' || externalVerify.token === node.token) ? externalVerify : verifyPayload ? { data: verifyPayload, token: node.token || activeReceipt?.token || '', url: activeReceipt?.url || '' } : null}
    <div class="sec-block">
      <div class="pane-lbl">What an outside verifier sees</div>
      {#if verifyLoading}
        <p class="mut sm">Checking proof…</p>
      {:else if resolvedVerify}
        <ReceiptXRay
          data={resolvedVerify.data}
          token={resolvedVerify.token}
          verifyUrl={resolvedVerify.url}
          borderless
          stampAnimate
          onOpenSource={(shard, seq) => jumpToShardFact(shard, seq)}
          {onToast}
        />
      {:else if activeReceipt}
        <p class="prose">{activeReceipt.answer || 'Citation proof'}</p>
      {/if}
    </div>

    {#if proofSeals.length > 0}
      <div class="sec-block lined">
        <div class="pane-lbl">Backing time-stamp</div>
        {#each proofSeals.slice(0, 2) as b (b.key)}
          <button type="button" class="conn-link" onclick={() => onNavigate({ kind: 'seal', key: b.key })}>
            <span class="cdot" class:ok={b.settled} class:amber={!b.settled}></span>
            <span class="cl-main">{prettyMemoryName(b.repo)} · {b.settled ? 'Sealed' : 'Sealing'}</span>
            <span class="cl-arr">→</span>
          </button>
        {/each}
      </div>
    {/if}
  {:else if activeClaim}
    <div class="sec-block">
      <div class="pane-lbl">What the buyer receives</div>
      <div class="mb-top">
        <strong class="ok">Matching request</strong>
        <span class="ok num sm">+{fmtSats(activeClaim.rewardSats || 50)} sats</span>
      </div>
      <textarea class="ta" rows="4" bind:value={claimDraft} onblur={() => void recheckPrivacy()}></textarea>
      <div class="act-row">
        <button type="button" class="btn-pri sm" disabled={claimBusy || claimVerdict === 'blocked'} onclick={() => void fulfillMatch(activeClaim)}>
          {claimBusy ? 'Sharing…' : `Scrub & share (+${fmtSats(activeClaim.rewardSats || 50)} sats)`}
        </button>
        <button type="button" class="btn-ghost sm" disabled={claimBusy} onclick={() => void recheckPrivacy()}>Re-check</button>
      </div>
    </div>
    <div class="sec-block lined">
      <div class="pane-lbl">Source memory</div>
      <button type="button" class="conn-link" onclick={() => jumpToShardFact(activeClaim.matchShard, activeClaim.matchSeq)}>
        <span class="cdot ok"></span>
        <span class="cl-main">{prettyMemoryName(activeClaim.matchShard)}</span>
        <span class="cl-arr">→</span>
      </button>
    </div>
  {:else if activeWant}
    <div class="sec-block">
      <div class="pane-lbl">Answer this buyer request</div>
      <p class="mut sm">Up to <strong class="amber num">{fmtSats(activeWant.maxSats)} sats</strong> · #{activeWant.domain}</p>
      <textarea class="ta" rows="4" bind:value={replyText} placeholder="Write verified knowledge to sell to this buyer…"></textarea>
      <div class="pub-form">
        <input type="number" min="1" class="in-num" bind:value={replyPrice} aria-label="Price in sats" />
        <span class="mut sm">sats</span>
        <button type="button" class="btn-pri sm" disabled={replyBusy || !replyText.trim()} onclick={() => void offerForWant()}>
          {replyBusy ? 'Offering…' : 'Scrub & offer'}
        </button>
      </div>
    </div>
  {:else if activeListing}
    <div class="sec-block">
      <div class="pane-lbl">Your private source behind this card</div>
      {#if listingLocalFacts.length > 0}
        {#each listingLocalFacts as lf (`${lf.shard}#${lf.seq}`)}
          <button type="button" class="conn-link" onclick={() => onNavigate({ kind: 'fact', shard: lf.shard, seq: lf.seq })}>
            <span class="cdot" class:ok={lf.settled}></span>
            <span class="cl-main">{firstLine(describeFact(lf).title, 82)}</span>
            <span class="cl-arr">→</span>
          </button>
        {/each}
      {:else}
        <p class="mut sm">{activeListing.records} private {activeListing.records === 1 ? 'record' : 'records'} backing this listing.</p>
      {/if}
      <div class="act-row">
        <button type="button" class="btn-ghost sm" onclick={() => void toggleListing(activeListing.shard, !activeListing.active)}>
          {activeListing.active ? 'Pause listing' : 'Resume listing'}
        </button>
        <button type="button" class="danger-link" onclick={() => void removeListing(activeListing.shard)}>Unlist</button>
      </div>
    </div>
  {:else if activeBounty}
    {@const paused = activeBounty.status.toLowerCase() === 'paused'}
    <div class="sec-block">
      <div class="pane-lbl">Active standing request</div>
      <p class="mut sm">{paused ? 'Paused' : 'Waiting for matching sellers'} · max {fmtSats(activeBounty.maxSats)} sats</p>
      <div class="act-row">
        <button type="button" class="btn-ghost sm" onclick={() => void toggleBounty(activeBounty.orderId, !paused)}>
          {paused ? 'Resume' : 'Pause'}
        </button>
        <button type="button" class="danger-link" onclick={() => void cancelBounty(activeBounty.orderId)}>Cancel</button>
      </div>
    </div>
  {:else if activeDeal}
    <div class="sec-block">
      <div class="pane-lbl">Trade record</div>
      <p class="mut sm">
        <strong class:ok={activeDeal.role === 'seller'}>{activeDeal.role === 'seller' ? 'Sold' : 'Acquired'}</strong>
        {#if activeDeal.priceSats} · {fmtSats(activeDeal.priceSats)} sats{/if}
        {#if activeDeal.at} · {agoMs(activeDeal.at)} ago{/if}
      </p>
      {#if activeDeal.deliveredText}
        <p class="prose">{activeDeal.deliveredText}</p>
      {/if}
      {#if activeDeal.shard}
        <button type="button" class="conn-link" onclick={() => jumpToShardFact(activeDeal.shard!)}>
          <span class="cdot ok"></span>
          <span class="cl-main">Open local memory: {prettyMemoryName(activeDeal.shard)}</span>
          <span class="cl-arr">→</span>
        </button>
      {/if}
    </div>
  {:else if activePeer}
    {@const trust = trustLabelForPeer(s, activePeer.pub)}
    <div class="sec-block">
      <div class="pane-lbl">Peer profile</div>
      <h2>{peerDisplayName(activePeer)}</h2>
      <p class="sm {trust.tone}">{trust.label}</p>
      {#if activePeer.sellDomains?.length}
        <div class="mc-tags">
          {#each activePeer.sellDomains as dom}<span>#{dom}</span>{/each}
        </div>
      {/if}
    </div>
  {:else}
    <div class="empty-pane">
      Select any item on the left to see how it appears to the Market and verifiers.
    </div>
  {/if}
</aside>

<style>
  .ext-pane {
    position: sticky;
    top: 72px;
    max-height: calc(100vh - 88px);
    overflow-y: auto;
    padding: 0.2rem 0.25rem 2rem 1.4rem;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }

  .back-btn {
    width: fit-content;
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }

  .sec-block {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .sec-block.lined {
    padding-top: 1rem;
    border-top: 1px solid var(--line);
  }
  .pane-lbl {
    font-size: var(--text-sm);
    color: var(--mut2);
    font-weight: 500;
  }
  h2 {
    margin: 0;
    font-size: var(--text-heading);
    font-weight: 600;
    letter-spacing: -0.02em;
  }
  .prose {
    margin: 0;
    font-size: var(--text-body);
    line-height: 1.6;
    color: var(--ink);
  }

  /* Market Card Preview ("What the Market sees") */
  .mkt-card {
    padding: 0.95rem 1rem;
    border-radius: var(--radius-lg);
    background: var(--surf);
    border: 1px solid var(--line2);
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .mkt-card.live {
    border-color: var(--ok-line);
    background: linear-gradient(160deg, rgb(74 222 128 / 6%), var(--surf) 55%);
  }
  .mkt-card.private {
    border-style: dashed;
    background: var(--bg-deep);
  }
  .mc-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
  }
  .mc-title-wrap {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    min-width: 0;
  }
  .mc-title-wrap strong {
    font-size: 15px;
    color: var(--ink);
  }
  .mc-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .mc-dot.ok {
    background: var(--ok);
  }
  .mc-price {
    font-size: var(--text-body);
    font-weight: 700;
    color: var(--amber);
    white-space: nowrap;
  }
  .mc-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem 0.75rem;
    font-size: var(--text-sm);
    color: var(--ink2);
  }
  .mc-tags {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
  }
  .mc-tags span {
    font-size: var(--text-sm);
    color: var(--mut);
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.1rem 0.45rem;
  }
  .mc-shield {
    font-size: var(--text-sm);
    color: var(--ok);
    opacity: 0.9;
  }
  .mc-note {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--mut);
    line-height: 1.5;
  }
  .mc-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding-top: 0.55rem;
    border-top: 1px solid var(--line);
  }
  .mc-acts {
    display: flex;
    gap: 0.75rem;
  }

  .audit-row {
    display: flex;
    justify-content: space-between;
    gap: 0.75rem;
    font-size: var(--text-sm);
    color: var(--ink2);
  }

  .conn-link,
  .conn-plain {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 0.55rem;
    padding: 0.48rem 0.65rem;
    border-radius: 8px;
    border: 0;
    background: var(--surf);
    color: var(--ink);
    text-align: left;
    font-size: var(--text-sm);
    transition: background-color 140ms var(--ease);
  }
  .conn-link {
    cursor: pointer;
  }
  .conn-link:hover {
    background: var(--surf2);
  }
  .cdot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .cdot.ok {
    background: var(--ok);
  }
  .cdot.amber {
    background: var(--amber);
  }
  .cdot.bad {
    background: var(--bad);
  }
  .cl-main {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .cl-arr {
    color: var(--mut2);
  }
  .conn-link:hover .cl-arr {
    color: var(--amber);
  }

  .match-box {
    padding: 0.8rem;
    border-radius: var(--radius);
    background: var(--ok-soft);
    border: 1px solid var(--ok-line);
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  .mb-top {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
    font-size: var(--text-sm);
  }
  .mb-q {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--ink);
  }
  .cg-lbl {
    font-size: var(--text-sm);
    color: var(--mut);
  }

  .pub-form {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .in-sm,
  .in-num,
  .ta {
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.4rem 0.6rem;
    font-size: var(--text-sm);
  }
  .in-sm {
    flex: 1;
    min-width: 100px;
  }
  .in-num {
    width: 72px;
    text-align: right;
  }
  .ta {
    width: 100%;
    resize: vertical;
    line-height: 1.5;
  }

  .act-row {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    flex-wrap: wrap;
  }
  .foot-links {
    display: flex;
    align-items: center;
    gap: 1.1rem;
    padding-top: 0.65rem;
    border-top: 1px solid var(--line);
  }
  .foot-btn,
  .inline-btn,
  .danger-link {
    background: none;
    border: 0;
    padding: 0;
    font-size: var(--text-sm);
    cursor: pointer;
    text-decoration: none;
  }
  .foot-btn {
    color: var(--mut);
  }
  .foot-btn:hover {
    color: var(--ink);
  }
  .foot-btn.accent,
  .inline-btn {
    color: var(--amber);
    font-weight: 500;
  }
  .danger-link {
    color: var(--bad);
    text-align: left;
  }

  .sub-box {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding: 0.7rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: var(--radius);
  }
  .sb-top {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .file-pre {
    margin: 0;
    max-height: 240px;
    overflow: auto;
    font-size: var(--text-sm);
    color: var(--ink2);
    white-space: pre-wrap;
    word-break: break-word;
  }
  .tech-kv {
    margin: 0;
    display: grid;
    grid-template-columns: 88px minmax(0, 1fr);
    gap: 0.24rem 0.6rem;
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
  .empty-pane {
    padding: 2.5rem 0.5rem;
    color: var(--mut);
    font-size: var(--text-sm);
  }

  .btn-pri {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.42rem 0.85rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-pri.sm {
    padding: 0.35rem 0.75rem;
  }
  .btn-pri:disabled {
    opacity: 0.45;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.38rem 0.78rem;
    font-size: var(--text-sm);
    cursor: pointer;
    width: fit-content;
  }
  .btn-ghost.sm {
    padding: 0.34rem 0.7rem;
  }
  .btn-ghost:hover {
    border-color: var(--amber);
    color: var(--ink);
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

  @media (max-width: 900px) {
    .ext-pane {
      position: static;
      max-height: none;
      padding: 1.25rem 0 0;
      border-top: 1px solid var(--line);
    }
  }
</style>
