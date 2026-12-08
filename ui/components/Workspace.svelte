<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    BoxCatalogItem,
    FeedFragment,
    PulseSignal,
    StageLens,
    State,
    ThreadNode,
    VerifyReceiptPayload
  } from '../lib/types'
  import {
    buildNotebooks,
    buildSeals,
    deduplicateFacts,
    deduplicateReceipts,
    deduplicateWants,
    describeFact,
    humanFreshness,
    humanUsageRights,
    isInternalToolRecord,
    peerDisplayName,
    receiptKey,
    trustLabelForPeer
  } from '../lib/graph'
  import { downloadReceiptBundle, operatorJSON, postJSON, proveReceiptBundle } from '../lib/api'
  import { agoMs, agoUnix, bytesToBase64, firstLine, fmtSats, prettyMemoryName } from '../lib/format'
  import ThreadPanel from './ThreadPanel.svelte'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    s: State
    pulse: PulseSignal | null
    lens: StageLens
    marketEnabled: boolean
    notebookFilter: string
    initialVerifyToken: string
    incomingFiles: File[]
    incomingCapsule: File | null
    incomingReceiptFile: File | null
    onClearVerifyToken: () => void
    onClearIncoming: () => void
    onNotebookFilterChange: (nb: string) => void
    onSelectLens: (l: StageLens) => void
    onFireWire: (wire: string) => void
    onForgetFact: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    pulse,
    lens,
    marketEnabled,
    notebookFilter,
    initialVerifyToken,
    incomingFiles,
    incomingCapsule,
    incomingReceiptFile,
    onClearVerifyToken,
    onClearIncoming,
    onNotebookFilterChange,
    onSelectLens,
    onFireWire,
    onForgetFact,
    onRefresh,
    onToast
  }: Props = $props()

  let selected = $state<ThreadNode>(null)
  let history = $state<ThreadNode[]>([])
  let activeBox = $state<BoxCatalogItem | null>(null)

  function selectNode(next: ThreadNode, push = false) {
    activeBox = null
    if (push && selected) history = [...history, selected]
    else if (!push) history = []
    selected = next
  }

  function goBack() {
    if (history.length === 0) return
    const prev = history[history.length - 1]
    history = history.slice(0, -1)
    activeBox = null
    selected = prev
  }

  const notebooks = $derived(buildNotebooks(s))
  const seals = $derived(buildSeals(s))
  const totalEntries = $derived(Math.max(s.memory?.records ?? 0, (s.feed ?? []).length))
  const anchoredEntries = $derived(s.memory?.anchored ?? 0)
  const queuedEntries = $derived(Math.max(0, s.memory?.unproven ?? totalEntries - anchoredEntries))

  const listedByShard = $derived.by(() => {
    const m = new Map<string, State['market'][number]>()
    for (const l of s.market ?? []) m.set(l.shard, l)
    return m
  })
  const matchedShards = $derived(new Set((s.claimable ?? []).map((c) => c.matchShard)))

  // Remember lens state
  let rememberText = $state('')
  let rememberBusy = $state(false)
  let filterOpen = $state(false)
  let searchQuery = $state('')
  let remoteFeed = $state<FeedFragment[] | null>(null)
  let feedReqId = 0
  let importOpen = $state(false)
  let importSource = $state('')
  let importBusy = $state(false)
  let fileInputEl = $state<HTMLInputElement | null>(null)

  // Anchor lens state
  let anchoring = $state(false)

  // Prove lens state
  let askQuery = $state('')
  let askBusy = $state(false)
  let askNoMatch = $state('')
  let proving = $state(false)

  // Verify lens state (standalone external verifier — zero duplicate local list!)
  let verifyInput = $state('')
  let verifyBusy = $state(false)
  let verifyErr = $state('')
  let externalVerify = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let verifyPickerEl = $state<HTMLInputElement | null>(null)

  // Market lens state (Storefront first so published Memory Cards shine!)
  let marketQuery = $state('')
  let marketMaxSats = $state('100')
  let marketBusy = $state(false)
  let marketTab = $state<'storefront' | 'requests' | 'deals' | 'tools'>('storefront')
  let boxes = $state<BoxCatalogItem[]>([])

  async function loadBoxes() {
    if (!marketEnabled) return
    try {
      const r = await fetch('/v1/boxes/catalog')
      if (r.ok) {
        const j = (await r.json()) as { boxes?: BoxCatalogItem[] }
        boxes = j.boxes ?? []
      }
    } catch {}
  }

  onMount(() => {
    void loadBoxes()
  })

  $effect(() => {
    if (notebookFilter) filterOpen = true
  })

  const isFiltered = $derived(Boolean(notebookFilter || searchQuery.trim()))
  $effect(() => {
    const nb = notebookFilter
    const q = searchQuery.trim()
    const _seq = pulse?.seq ?? 0
    void _seq
    if (!nb && !q) {
      remoteFeed = null
      return
    }
    const id = ++feedReqId
    const t = setTimeout(() => {
      const p = new URLSearchParams({ limit: '60' })
      if (nb) p.set('memory', nb)
      if (q) p.set('q', q)
      void fetch(`/v1/feed?${p.toString()}`)
        .then((r) => (r.ok ? r.json() : null))
        .then((j: { entries?: FeedFragment[] } | null) => {
          if (id === feedReqId) remoteFeed = j?.entries ?? []
        })
        .catch(() => {
          if (id === feedReqId) remoteFeed = null
        })
    }, q ? 160 : 0)
    return () => clearTimeout(t)
  })

  // Strictly unique human memories (no internal skills/WASM binaries or identical duplicates!)
  const visibleFacts = $derived.by(() => {
    const base = isFiltered && remoteFeed !== null ? remoteFeed : (s.feed ?? [])
    const q = searchQuery.trim().toLowerCase()
    const filtered = base.filter((f) => {
      if (isInternalToolRecord(f)) return false
      if (notebookFilter && f.shard !== notebookFilter) return false
      if (!q) return true
      return `${f.shard} ${f.text}`.toLowerCase().includes(q)
    })
    return deduplicateFacts(filtered)
  })

  const uniqueReceipts = $derived(deduplicateReceipts(s.receipts?.list ?? []))
  const claimable = $derived(s.claimable ?? [])
  const uniqueWants = $derived(deduplicateWants(s.net.unmatchedWants ?? []))
  const listings = $derived(s.market ?? [])
  const bounties = $derived(s.automation?.standingOrders ?? [])
  const deals = $derived(s.automation?.deals ?? [])
  const peers = $derived(s.net.peers ?? [])

  function pickDefaultForMarketTab(tab: typeof marketTab) {
    history = []
    activeBox = null
    if (tab === 'storefront') {
      if (listings.length > 0) selected = { kind: 'market', sub: 'listing', id: listings[0].shard }
      else if (claimable.length > 0) {
        const c = claimable[0]
        selected = { kind: 'market', sub: 'claim', id: c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}` }
      } else if (peers.length > 0) selected = { kind: 'market', sub: 'peer', id: peers[0].pub }
      else selected = null
    } else if (tab === 'requests') {
      if (claimable.length > 0) {
        const c = claimable[0]
        selected = { kind: 'market', sub: 'claim', id: c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}` }
      } else if (uniqueWants.length > 0) selected = { kind: 'market', sub: 'want', id: uniqueWants[0].want.wantId }
      else if (bounties.length > 0) selected = { kind: 'market', sub: 'bounty', id: bounties[0].orderId }
      else selected = null
    } else if (tab === 'deals') {
      selected = deals.length > 0 ? { kind: 'market', sub: 'deal', id: deals[0].op } : null
    } else if (tab === 'tools') {
      selected = null
      activeBox = boxes[0] ?? null
    }
  }

  // Auto-select the exact first visible item whenever lens changes
  let lastLens = $state<StageLens | null>(null)
  $effect(() => {
    if (lens === lastLens && (selected !== null || activeBox !== null || lens === 'verify')) return
    lastLens = lens
    history = []
    activeBox = null
    if (lens === 'remember' && visibleFacts.length > 0) {
      selected = { kind: 'fact', shard: visibleFacts[0].fact.shard, seq: visibleFacts[0].fact.seq }
    } else if (lens === 'anchor' && seals.length > 0) {
      selected = { kind: 'seal', key: seals[0].key }
    } else if (lens === 'prove' && uniqueReceipts.length > 0) {
      selected = { kind: 'proof', key: receiptKey(uniqueReceipts[0].receipt), token: uniqueReceipts[0].receipt.token }
    } else if (lens === 'market') {
      if (listings.length === 0 && claimable.length === 0 && uniqueWants.length > 0) marketTab = 'requests'
      pickDefaultForMarketTab(marketTab)
    } else {
      selected = null
    }
  })

  $effect(() => {
    if (initialVerifyToken) {
      const tok = initialVerifyToken
      onClearVerifyToken()
      verifyInput = tok
      void verifyTokenOrJson(tok)
    }
  })
  $effect(() => {
    if (incomingReceiptFile) {
      const f = incomingReceiptFile
      onClearIncoming()
      void verifyBundleFile(f)
    }
  })
  $effect(() => {
    if (incomingFiles.length > 0) {
      const list = [...incomingFiles]
      onClearIncoming()
      void ingestFiles(list)
    }
  })
  $effect(() => {
    if (incomingCapsule) {
      const f = incomingCapsule
      onClearIncoming()
      void importCapsuleFile(f)
    }
  })

  async function saveFact(e?: Event) {
    e?.preventDefault()
    const text = rememberText.trim()
    if (!text || rememberBusy) return
    rememberBusy = true
    try {
      const shard = notebookFilter || 'default'
      const r = await postJSON<{ seq?: number; shard?: string; error?: string }>('/v1/tools/remember', {
        shard,
        text,
        autoAnchor: false
      })
      if (!r.ok) {
        onToast(r.data.error ?? 'Could not save', true)
        return
      }
      rememberText = ''
      onFireWire('1-2')
      await onRefresh()
      if (r.data.seq) selectNode({ kind: 'fact', shard: r.data.shard || shard, seq: r.data.seq })
      onToast('Saved · sealing automatically')
    } finally {
      rememberBusy = false
    }
  }

  async function ingestFiles(files: File[]) {
    importBusy = true
    try {
      const docs: Array<{ path: string; markdown: string; mediaType?: string }> = []
      for (const f of files.slice(0, 24)) {
        const txt = await f.text()
        if (txt.trim()) docs.push({ path: f.name, markdown: txt, mediaType: f.type || 'text/plain' })
      }
      if (docs.length === 0) return
      const res = await operatorJSON<{ createdFragments?: number }>(
        'POST',
        '/v1/tools/ingest',
        { extractedDocs: docs, scrubPrivate: true, autoAnchor: false, ...(notebookFilter ? { repo: notebookFilter } : {}) },
        'Import files'
      )
      if (!res || !res.ok) {
        if (res) onToast(res.data.error ?? 'Import failed', true)
        return
      }
      importOpen = false
      onFireWire('1-2')
      onToast(`Imported ${res.data.createdFragments ?? docs.length} items`)
      await onRefresh()
    } finally {
      importBusy = false
    }
  }

  async function importSourcePath() {
    const src = importSource.trim()
    if (!src || importBusy) return
    importBusy = true
    try {
      const res = await operatorJSON<{ createdFragments?: number }>(
        'POST',
        '/v1/tools/ingest',
        { source: src, scrubPrivate: true, autoAnchor: false },
        'Import source'
      )
      if (!res || !res.ok) {
        if (res) onToast(res.data.error ?? 'Import failed', true)
        return
      }
      importSource = ''
      importOpen = false
      onFireWire('1-2')
      onToast(`Imported ${res.data.createdFragments ?? 1} items`)
      await onRefresh()
    } finally {
      importBusy = false
    }
  }

  async function importCapsuleFile(f: File) {
    importBusy = true
    try {
      const bytes = new Uint8Array(await f.arrayBuffer())
      const b64 = bytesToBase64(bytes)
      const ins = await fetch('/v1/capsules/inspect', {
        method: 'POST',
        headers: { 'content-type': 'application/octet-stream' },
        body: bytes
      })
      const info = (await ins.json().catch(() => ({}))) as { repo?: string; branch?: string; verification?: { ok?: boolean; reason?: string }; error?: string }
      if (!ins.ok || !info.verification?.ok) {
        onToast(info.verification?.reason || info.error || 'Capsule failed offline verification', true)
        return
      }
      const imp = await operatorJSON(
        'POST',
        '/v1/capsules/import',
        { capsuleBase64: b64, targetRepo: info.repo || 'imported', targetBranch: info.branch || 'main', mergeIntoMain: true },
        'Import verified capsule'
      )
      if (imp && imp.ok) {
        onToast(`Imported ${prettyMemoryName(info.repo || 'capsule')}`)
        await onRefresh()
      }
    } finally {
      importBusy = false
    }
  }

  async function anchorShard(shard?: string) {
    if (anchoring) return
    const targets = shard
      ? [shard]
      : Array.from(new Set((s.feed ?? []).filter((f) => !f.anchorTxid && !f.settled).map((f) => f.shard))).slice(0, 4)
    if (targets.length === 0) targets.push('default')
    anchoring = true
    try {
      for (const sh of targets) {
        const r = await operatorJSON('POST', '/v1/tools/anchor', { shard: sh }, `Seal ${prettyMemoryName(sh)}`)
        if (!r) return
        if (!r.ok) {
          onToast(r.data.error ?? 'Sealing failed', true)
          return
        }
      }
      onFireWire('2-3')
      onToast('Sealed in time')
      await onRefresh()
    } finally {
      anchoring = false
    }
  }

  async function proveFact(f: FeedFragment) {
    if (proving) return
    proving = true
    try {
      let res = await proveReceiptBundle({ memory: f.shard, seq: f.seq })
      if (!res.ok && res.error && res.error.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ memory: f.shard, seq: f.seq, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not create proof', true)
        return
      }
      const fname = downloadReceiptBundle(res.bundle, `${f.shard}-${f.seq}`)
      onFireWire('3-4')
      await verifyBundleObject(res.bundle, false)
      onToast(`Proof ready (${fname})`)
      await onRefresh()
    } finally {
      proving = false
    }
  }

  async function askWithProof(e?: Event) {
    e?.preventDefault()
    const q = askQuery.trim()
    if (!q || askBusy) return
    askBusy = true
    askNoMatch = ''
    try {
      const rec = await postJSON<{ results?: Array<{ shard?: string; seq?: number; text?: string }>; error?: string }>(
        '/v1/tools/recall',
        { query: q, limit: 6 }
      )
      if (!rec.ok) {
        onToast(rec.data.error ?? 'Recall failed', true)
        return
      }
      const hits = rec.data.results ?? []
      if (hits.length === 0) {
        askNoMatch = q
        return
      }
      const draft = hits.slice(0, 3).map((h) => (h.text ?? '').trim()).filter(Boolean).join(' ')
      const cites = hits.slice(0, 3).filter((h) => h.shard && h.seq).map((h) => ({ shard: h.shard, seq: h.seq }))
      const ga = await postJSON<{ receiptToken?: string; error?: string }>('/v1/tools/groundedAnswer', {
        question: q,
        draftAnswer: draft,
        citations: cites
      })
      if (!ga.ok || !ga.data.receiptToken) {
        onToast(ga.data.error ?? 'Could not create proof', true)
        return
      }
      const tok = ga.data.receiptToken
      askQuery = ''
      onFireWire('3-4')
      await onRefresh()
      selectNode({ kind: 'proof', key: tok, token: tok })
      onToast('Proof created')
    } finally {
      askBusy = false
    }
  }

  async function verifyBundleObject(bundle: Record<string, unknown>, stayInVerify = true) {
    verifyBusy = true
    verifyErr = ''
    try {
      const r = await fetch('/v1/verify/bundle', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify(bundle)
      })
      const j = (await r.json().catch(() => ({}))) as {
        ok?: boolean
        verdict?: 'green' | 'amber' | 'red'
        reason?: string
        error?: string
        receiptToken?: string
        answer?: string
        truthNote?: string
        citations?: Array<{ shard: string; seq: number; anchorTxId?: string; blockHeight?: number; unanchoredDraft?: boolean; preview?: string }>
      }
      if (!r.ok && j.error) {
        verifyErr = j.error
        return
      }
      const cites = j.citations ?? []
      externalVerify = {
        token: j.receiptToken ?? '',
        url: j.receiptToken ? `/verify#${encodeURIComponent(j.receiptToken)}` : '/verify',
        data: {
          ok: j.ok,
          kind: 'memory',
          verdict: j.verdict ?? (j.ok ? 'green' : 'red'),
          reason: j.reason ?? j.error,
          truthNote: j.truthNote,
          receiptToken: j.receiptToken,
          citationsChecked: cites.length,
          citationsMined: cites.filter((c) => Boolean(c.anchorTxId) && !c.unanchoredDraft).length,
          sources: cites.map((c, idx) => ({
            index: idx + 1,
            shard: c.shard,
            seq: c.seq,
            snippet: c.preview,
            settled: Boolean(c.blockHeight && c.blockHeight > 0),
            anchorTxid: c.anchorTxId
          })),
          receipt: { answer: j.answer, token: j.receiptToken }
        }
      }
      if (!stayInVerify) {
        selectNode({ kind: 'proof', key: j.receiptToken || '__external__', token: j.receiptToken }, true)
      }
    } finally {
      verifyBusy = false
    }
  }

  async function verifyBundleFile(f: File) {
    verifyErr = ''
    try {
      const parsed = JSON.parse(await f.text()) as Record<string, unknown>
      await verifyBundleObject(parsed, true)
    } catch {
      verifyErr = 'Could not read proof file.'
    }
  }

  async function verifyTokenOrJson(raw: string) {
    const clean = raw.trim()
    if (!clean) return
    if (clean.startsWith('{')) {
      try {
        await verifyBundleObject(JSON.parse(clean) as Record<string, unknown>, true)
        return
      } catch {
        verifyErr = 'Invalid JSON.'
        return
      }
    }
    verifyBusy = true
    verifyErr = ''
    try {
      const r = await postJSON<VerifyReceiptPayload>('/v1/verify', { token: clean })
      if (!r.ok && !r.data.verdict) {
        verifyErr = r.data.error ?? 'Could not check proof'
        return
      }
      externalVerify = { data: r.data, token: clean, url: `/verify#${encodeURIComponent(clean)}` }
    } finally {
      verifyBusy = false
    }
  }

  async function askMarket(e?: Event, overrideQuestion?: string) {
    e?.preventDefault()
    const q = (overrideQuestion ?? marketQuery).trim()
    if (!q || marketBusy) return
    marketBusy = true
    try {
      const maxSats = Math.max(1, parseInt(marketMaxSats, 10) || 100)
      const r = await postJSON<{ ok?: boolean; mode?: string; error?: string }>('/v1/tools/buyCapsule', {
        question: q,
        domains: ['general'],
        maxSats
      })
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? 'Market request failed', true)
        return
      }
      marketQuery = ''
      askNoMatch = ''
      onFireWire('4-5')
      const isBounty = r.data.mode === 'bounty_posted' || r.data.mode === 'bounty'
      onToast(isBounty ? 'Standing request posted to Market' : 'Verified knowledge acquired')
      await onRefresh()
    } finally {
      marketBusy = false
    }
  }

  function isSelected(n: ThreadNode): boolean {
    if (!selected || !n || selected.kind !== n.kind) return false
    if (selected.kind === 'fact' && n.kind === 'fact') return selected.shard === n.shard && selected.seq === n.seq
    if (selected.kind === 'seal' && n.kind === 'seal') return selected.key === n.key
    if (selected.kind === 'proof' && n.kind === 'proof') return selected.key === n.key
    if (selected.kind === 'market' && n.kind === 'market') return selected.sub === n.sub && selected.id === n.id
    return false
  }
</script>

<input
  bind:this={fileInputEl}
  type="file"
  multiple
  class="hidden"
  onchange={(e) => {
    const inp = e.currentTarget as HTMLInputElement
    const list = Array.from(inp.files ?? [])
    inp.value = ''
    if (list.length === 1 && list[0].name.toLowerCase().endsWith('.nkt')) void importCapsuleFile(list[0])
    else if (list.length > 0) void ingestFiles(list)
  }}
/>

<input
  bind:this={verifyPickerEl}
  type="file"
  accept=".json,application/json"
  class="hidden"
  onchange={(e) => {
    const inp = e.currentTarget as HTMLInputElement
    const f = inp.files?.[0] ?? null
    inp.value = ''
    if (f) void verifyBundleFile(f)
  }}
/>

{#if lens === 'verify'}
  <!-- Dedicated, zero-duplication Verify portal (never repeats local proofs!) -->
  <section class="verify-solo" aria-label="Verify external proof">
    <form
      class="omnibar"
      onsubmit={(e) => {
        e.preventDefault()
        void verifyTokenOrJson(verifyInput)
      }}
    >
      <input
        type="text"
        class="omni-in"
        bind:value={verifyInput}
        placeholder="Paste a proof code (nektarr1.) or drop any .receipt.json file…"
        disabled={verifyBusy}
      />
      <button type="button" class="sub-btn" disabled={verifyBusy} onclick={() => verifyPickerEl?.click()}>
        Choose file
      </button>
      {#if verifyInput.trim()}
        <button type="submit" class="omni-go" disabled={verifyBusy}>{verifyBusy ? '…' : 'Check'}</button>
      {/if}
    </form>

    {#if verifyErr}
      <p class="bad sm">{verifyErr}</p>
    {/if}

    {#if externalVerify}
      <ReceiptXRay
        data={externalVerify.data}
        token={externalVerify.token}
        verifyUrl={externalVerify.url}
        stampAnimate
        onOpenSource={(shard, seq) => {
          onSelectLens('remember')
          const hit = (s.feed ?? []).find((f) => f.shard === shard && (!seq || f.seq === seq))
          if (hit) selectNode({ kind: 'fact', shard: hit.shard, seq: hit.seq })
        }}
        {onToast}
      />
    {:else}
      <button type="button" class="drop-area" onclick={() => verifyPickerEl?.click()}>
        <strong>Drop a .receipt.json proof file here</strong>
        <span>Checks origin, integrity, and Bitcoin time-stamp completely offline.</span>
      </button>
    {/if}
  </section>
{:else}
  <div class="split">
    <section class="list-col" aria-label="Workspace list">
      {#if lens === 'remember'}
        <form class="omnibar" onsubmit={saveFact}>
          <input
            type="text"
            class="omni-in"
            bind:value={rememberText}
            placeholder="Remember something…"
            disabled={rememberBusy}
          />
          <button
            type="button"
            class="omni-ico"
            class:on={filterOpen || Boolean(notebookFilter)}
            onclick={() => (filterOpen = !filterOpen)}
            title="Filter memories"
            aria-label="Filter memories"
          >
            <svg viewBox="0 0 24 24" width="15" height="15">
              <circle cx="11" cy="11" r="7" fill="none" stroke="currentColor" stroke-width="1.8" />
              <path d="M20 20l-3.5-3.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
            </svg>
          </button>
          <button
            type="button"
            class="omni-ico"
            class:on={importOpen}
            onclick={() => (importOpen = !importOpen)}
            title="Import files, folder, or .nkt"
            aria-label="Import"
          >
            <svg viewBox="0 0 24 24" width="15" height="15">
              <path d="M12 5v14M5 12h14" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" />
            </svg>
          </button>
          {#if rememberText.trim()}
            <button type="submit" class="omni-go" disabled={rememberBusy}>{rememberBusy ? '…' : 'Save'}</button>
          {/if}
        </form>

        {#if filterOpen}
          <div class="sub-bar">
            <input type="search" class="sub-in" bind:value={searchQuery} placeholder="Search memories…" />
            {#if notebooks.length > 1}
              <select
                class="sub-sel"
                value={notebookFilter}
                onchange={(e) => onNotebookFilterChange(e.currentTarget.value)}
                aria-label="Filter notebook"
              >
                <option value="">All notebooks</option>
                {#each notebooks as nb (nb.id)}
                  <option value={nb.id}>{nb.name}</option>
                {/each}
              </select>
            {/if}
          </div>
        {/if}

        {#if importOpen}
          <div class="sub-bar">
            <input
              type="text"
              class="sub-in"
              bind:value={importSource}
              placeholder="Paste URL or folder path…"
              onkeydown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  void importSourcePath()
                }
              }}
            />
            <button type="button" class="sub-btn" disabled={importBusy || !importSource.trim()} onclick={() => void importSourcePath()}>
              Import
            </button>
            <button type="button" class="sub-btn" disabled={importBusy} onclick={() => fileInputEl?.click()}>
              Choose files
            </button>
          </div>
        {/if}

        <div class="rows" role="listbox" aria-label="Saved memories">
          {#each visibleFacts as grp (`${grp.fact.shard}#${grp.fact.seq}`)}
            {@const f = grp.fact}
            {@const info = describeFact(f)}
            {@const listing = marketEnabled ? listedByShard.get(f.shard) : undefined}
            {@const wanted = marketEnabled && matchedShards.has(f.shard)}
            {@const active = isSelected({ kind: 'fact', shard: f.shard, seq: f.seq })}
            <button
              type="button"
              role="option"
              aria-selected={active}
              class="mem-row"
              class:active
              onclick={() => selectNode({ kind: 'fact', shard: f.shard, seq: f.seq })}
            >
              <div class="mr-main">
                <span class="mr-txt" class:dim={info.locked}>
                  {#if info.locked}
                    <svg viewBox="0 0 24 24" width="13" height="13" class="lock-ico" aria-hidden="true">
                      <rect x="5" y="11" width="14" height="10" rx="2" fill="none" stroke="currentColor" stroke-width="1.8" />
                      <path d="M8 11V7a4 4 0 0 1 8 0v4" fill="none" stroke="currentColor" stroke-width="1.8" />
                    </svg>
                  {/if}
                  {info.title}
                </span>
                <span class="mr-sub">
                  <span class="dot" class:ok={info.sealed} class:amber={info.broadcast}></span>
                  <span>{prettyMemoryName(f.shard)}</span>
                  {#if listing?.active}<span class="ok num">· On Market ({listing.offers || `${fmtSats(listing.priceSats ?? 0)} sats`})</span>{/if}
                  {#if wanted}<span class="amber">· Buyer match</span>{/if}
                  {#if grp.count > 1}<span class="num">· ×{grp.count}</span>{/if}
                  {#if f.createdAt}<span>· {agoUnix(f.createdAt)}</span>{/if}
                </span>
              </div>
            </button>
          {:else}
            <div class="empty">Type anything above to save your first verifiable memory.</div>
          {/each}
        </div>
      {:else if lens === 'anchor'}
        <div class="omnibar static">
          <span class="hb-txt">
            {#if queuedEntries > 0}
              <span class="amber num">{queuedEntries} waiting</span> · sealing automatically
            {:else}
              Everything sealed · automatic 20s sealing
            {/if}
          </span>
          <button type="button" class="omni-go" disabled={anchoring} onclick={() => void anchorShard()}>
            {anchoring ? 'Sealing…' : 'Seal now'}
          </button>
        </div>

        <div class="rows" role="listbox" aria-label="Time-stamp seals">
          {#each seals as b (b.key)}
            {@const active = isSelected({ kind: 'seal', key: b.key })}
            <button
              type="button"
              role="option"
              aria-selected={active}
              class="row"
              class:active
              onclick={() => selectNode({ kind: 'seal', key: b.key })}
            >
              <span class="dot" class:ok={b.settled} class:amber={!b.settled}></span>
              <span class="row-txt">
                {prettyMemoryName(b.repo)}
                <span class="mut"> · {b.count} {b.count === 1 ? 'item' : 'items'}</span>
              </span>
              <span class="row-end">
                {#if b.createdAt}<span class="cue">{agoUnix(b.createdAt)}</span>{/if}
              </span>
            </button>
          {:else}
            <div class="empty">No time-stamps sealed yet.</div>
          {/each}
        </div>
      {:else if lens === 'prove'}
        <form class="omnibar" onsubmit={askWithProof}>
          <input
            type="text"
            class="omni-in"
            bind:value={askQuery}
            placeholder="Ask your memories to create a proof…"
            disabled={askBusy}
          />
          {#if askQuery.trim()}
            <button type="submit" class="omni-go" disabled={askBusy}>{askBusy ? '…' : 'Prove'}</button>
          {/if}
        </form>

        {#if askNoMatch}
          <div class="sub-bar">
            <span class="mut sm">Nothing in your memories matched "{firstLine(askNoMatch, 48)}".</span>
            {#if marketEnabled}
              <button
                type="button"
                class="sub-btn accent"
                disabled={marketBusy}
                onclick={() => {
                  const q = askNoMatch
                  onSelectLens('market')
                  void askMarket(undefined, q)
                }}
              >
                Ask the Market →
              </button>
            {/if}
          </div>
        {/if}

        <div class="rows" role="listbox" aria-label="Proof cards">
          {#each uniqueReceipts as grp (receiptKey(grp.receipt))}
            {@const r = grp.receipt}
            {@const key = receiptKey(r)}
            {@const active = isSelected({ kind: 'proof', key })}
            <button
              type="button"
              role="option"
              aria-selected={active}
              class="row"
              class:active
              onclick={() => selectNode({ kind: 'proof', key, token: r.token })}
            >
              <span class="dot" class:ok={r.verdict === 'green' || r.anchored} class:amber={r.verdict !== 'red' && !r.anchored} class:bad={r.verdict === 'red'}></span>
              <span class="row-txt">{firstLine(r.answer || `Citation from ${r.shards.map(prettyMemoryName).join(', ')}`, 100)}</span>
              <span class="row-end">
                {#if grp.count > 1}<span class="cue num">×{grp.count}</span>{/if}
                {#if r.at}<span class="cue">{agoUnix(Math.floor(r.at / 1000))}</span>{/if}
              </span>
            </button>
          {:else}
            <div class="empty">Ask a question above or select any memory to create a proof.</div>
          {/each}
        </div>
      {:else if lens === 'market' && marketEnabled}
        <form class="omnibar" onsubmit={(e) => void askMarket(e)}>
          <input
            type="text"
            class="omni-in"
            bind:value={marketQuery}
            placeholder="Ask the network for verified knowledge…"
            disabled={marketBusy}
          />
          {#if marketQuery.trim()}
            <input type="number" min="1" class="sats-mini" bind:value={marketMaxSats} title="Max sats" aria-label="Max sats" />
            <button type="submit" class="omni-go" disabled={marketBusy}>{marketBusy ? '…' : 'Ask'}</button>
          {/if}
        </form>

        <div class="quiet-tabs" role="tablist">
          <button
            type="button"
            role="tab"
            aria-selected={marketTab === 'storefront'}
            class:on={marketTab === 'storefront'}
            onclick={() => { marketTab = 'storefront'; pickDefaultForMarketTab('storefront') }}
          >
            Published ({listings.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={marketTab === 'requests'}
            class:on={marketTab === 'requests'}
            onclick={() => { marketTab = 'requests'; pickDefaultForMarketTab('requests') }}
          >
            Buyer requests ({claimable.length + uniqueWants.length + bounties.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={marketTab === 'deals'}
            class:on={marketTab === 'deals'}
            onclick={() => { marketTab = 'deals'; pickDefaultForMarketTab('deals') }}
          >
            Deals ({deals.length})
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={marketTab === 'tools'}
            class:on={marketTab === 'tools'}
            onclick={() => { marketTab = 'tools'; void loadBoxes(); pickDefaultForMarketTab('tools') }}
          >
            Tools ({boxes.length})
          </button>
        </div>

        {#if marketTab === 'storefront'}
          {#if listings.length > 0}
            <div class="card-grid" role="listbox" aria-label="Published Market cards">
              {#each listings as l (l.shard)}
                {@const active = isSelected({ kind: 'market', sub: 'listing', id: l.shard })}
                <button
                  type="button"
                  role="option"
                  aria-selected={active}
                  class="shelf-card"
                  class:active
                  onclick={() => selectNode({ kind: 'market', sub: 'listing', id: l.shard })}
                >
                  <div class="sc-top">
                    <span class="sc-title">
                      <span class="dot" class:ok={l.active}></span>
                      <strong>{prettyMemoryName(l.shard)}</strong>
                    </span>
                    <span class="sc-price num">{l.offers || `${fmtSats(l.priceSats ?? 0)} sats`}</span>
                  </div>
                  <div class="sc-meta">
                    {#if l.grade}<span>Grade {l.grade}</span>{/if}
                    <span>{l.records} {l.records === 1 ? 'record' : 'records'}</span>
                    <span>{humanFreshness(l.freshnessClass)}</span>
                    <span>{humanUsageRights(l.usageRights)}</span>
                  </div>
                  {#if l.domains?.length}
                    <div class="sc-tags">
                      {#each l.domains.slice(0, 4) as dom}<span>#{dom}</span>{/each}
                    </div>
                  {/if}
                  {#if l.works > 0}
                    <div class="sc-earned ok num">{l.works} {l.works === 1 ? 'sale' : 'sales'} · +{fmtSats(l.earned)} sats</div>
                  {/if}
                </button>
              {/each}
            </div>
          {:else if peers.length > 0}
            <div class="rows">
              {#each peers as p (p.pub)}
                {@const tr = trustLabelForPeer(s, p.pub)}
                <button
                  type="button"
                  class="row"
                  class:active={isSelected({ kind: 'market', sub: 'peer', id: p.pub })}
                  onclick={() => selectNode({ kind: 'market', sub: 'peer', id: p.pub })}
                >
                  <span class="dot" class:ok={tr.tone === 'ok'} class:amber={tr.tone === 'amber'}></span>
                  <span class="row-txt">{peerDisplayName(p)}</span>
                  <span class="row-end"><span class="cue">{tr.label}</span></span>
                </button>
              {/each}
            </div>
          {:else}
            <div class="empty">No memories published to Market yet. Select any memory in Remember to preview and publish it as a Market Card.</div>
          {/if}
        {:else if marketTab === 'requests'}
          <div class="rows" role="listbox" aria-label="Buyer requests">
            {#each claimable as c (c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`)}
              {@const cid = c.id || c.bountyId || `${c.matchShard}#${c.matchSeq}`}
              <button
                type="button"
                class="row"
                class:active={isSelected({ kind: 'market', sub: 'claim', id: cid })}
                onclick={() => selectNode({ kind: 'market', sub: 'claim', id: cid })}
              >
                <span class="dot ok"></span>
                <span class="row-txt">{firstLine(c.question, 95)} <span class="ok">· match</span></span>
                <span class="row-end"><span class="cue ok num">+{fmtSats(c.rewardSats || 50)}</span></span>
              </button>
            {/each}
            {#each uniqueWants as grp (grp.want.wantId)}
              {@const w = grp.want}
              <button
                type="button"
                class="row"
                class:active={isSelected({ kind: 'market', sub: 'want', id: w.wantId })}
                onclick={() => selectNode({ kind: 'market', sub: 'want', id: w.wantId })}
              >
                <span class="dot amber"></span>
                <span class="row-txt">{firstLine(w.query, 95)}</span>
                <span class="row-end">
                  {#if grp.count > 1}<span class="cue num">×{grp.count}</span>{/if}
                  <span class="cue amber num">{fmtSats(w.maxSats)}</span>
                </span>
              </button>
            {/each}
            {#each bounties as o (o.orderId)}
              <button
                type="button"
                class="row"
                class:active={isSelected({ kind: 'market', sub: 'bounty', id: o.orderId })}
                onclick={() => selectNode({ kind: 'market', sub: 'bounty', id: o.orderId })}
              >
                <span class="dot"></span>
                <span class="row-txt">{firstLine(o.query || (o.domains ?? []).join(', '), 95)} <span class="mut">· my request</span></span>
                <span class="row-end"><span class="cue num">{fmtSats(o.maxSats)}</span></span>
              </button>
            {/each}
            {#if claimable.length === 0 && uniqueWants.length === 0 && bounties.length === 0}
              <div class="empty">No open buyer requests right now.</div>
            {/if}
          </div>
        {:else if marketTab === 'deals'}
          <div class="rows" role="listbox" aria-label="Completed deals">
            {#each deals as d (d.op)}
              <button
                type="button"
                class="row"
                class:active={isSelected({ kind: 'market', sub: 'deal', id: d.op })}
                onclick={() => selectNode({ kind: 'market', sub: 'deal', id: d.op })}
              >
                <span class="dot" class:ok={d.role === 'seller'}></span>
                <span class="row-txt">
                  {d.role === 'seller' ? 'Sold' : 'Acquired'} · {firstLine(d.deliveredText || prettyMemoryName(d.shard || ''), 85)}
                </span>
                <span class="row-end">
                  {#if d.priceSats}<span class="cue num" class:ok={d.role === 'seller'}>{d.role === 'seller' ? '+' : '-'}{fmtSats(d.priceSats)}</span>{/if}
                  {#if d.at}<span class="cue">{agoMs(d.at)}</span>{/if}
                </span>
              </button>
            {:else}
              <div class="empty">No completed trades yet.</div>
            {/each}
          </div>
        {:else}
          <div class="rows" role="listbox" aria-label="Pay-per-call tools">
            {#each boxes as b (b.name + b.version)}
              <button
                type="button"
                class="row"
                class:active={activeBox?.name === b.name}
                onclick={() => {
                  selected = null
                  activeBox = b
                }}
              >
                <span class="dot ok"></span>
                <span class="row-txt">{b.name} <span class="mut">v{b.version}</span></span>
                <span class="row-end"><span class="cue num">{fmtSats(b.callPriceSats)} sats</span></span>
              </button>
            {:else}
              <div class="empty">No pay-per-call tools published yet.</div>
            {/each}
          </div>
        {/if}
      {/if}
    </section>

    <ThreadPanel
      {s}
      {seals}
      node={selected}
      canBack={history.length > 0}
      {marketEnabled}
      {externalVerify}
      {activeBox}
      {proving}
      {anchoring}
      onBack={goBack}
      onNavigate={(next) => selectNode(next, true)}
      onProveFact={proveFact}
      onAnchorShard={(sh) => anchorShard(sh)}
      {onForgetFact}
      {onRefresh}
      {onToast}
    />
  </div>
{/if}

<style>
  .hidden {
    display: none;
  }

  .verify-solo {
    max-width: 720px;
    margin: 0 auto;
    padding: 1.8rem 1.4rem 3rem;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }
  .drop-area {
    padding: 3rem 1.5rem;
    border: 1.5px dashed var(--line2);
    border-radius: var(--radius-lg);
    background: var(--surf);
    color: var(--ink);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.35rem;
    cursor: pointer;
    transition: border-color 140ms var(--ease);
  }
  .drop-area:hover {
    border-color: var(--amber);
  }
  .drop-area span {
    font-size: var(--text-sm);
    color: var(--mut);
  }

  .split {
    max-width: 1180px;
    margin: 0 auto;
    padding: 1.2rem 1.4rem 3rem;
    display: grid;
    grid-template-columns: minmax(0, 1.45fr) minmax(320px, 0.95fr);
    gap: 0;
    align-items: start;
  }

  .list-col {
    min-width: 0;
    padding-right: 1.4rem;
    border-right: 1px solid var(--line);
    min-height: calc(100vh - 96px);
    display: flex;
    flex-direction: column;
    gap: 0.7rem;
  }

  .omnibar {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    padding: 0.25rem 0.35rem 0.25rem 0.8rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
  }
  .omnibar:focus-within {
    border-color: var(--line2);
  }
  .omnibar.static {
    padding: 0.5rem 0.6rem 0.5rem 0.85rem;
    justify-content: space-between;
  }
  .hb-txt {
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .omni-in {
    flex: 1;
    min-width: 0;
    background: transparent;
    border: 0;
    color: var(--ink);
    font-size: var(--text-body);
    padding: 0.45rem 0;
    outline: none;
  }
  .omni-in::placeholder {
    color: var(--mut2);
  }
  .omni-ico {
    width: 30px;
    height: 30px;
    display: grid;
    place-items: center;
    background: transparent;
    border: 0;
    border-radius: 7px;
    color: var(--mut);
    cursor: pointer;
  }
  .omni-ico:hover,
  .omni-ico.on {
    background: var(--surf2);
    color: var(--ink);
  }
  .omni-go {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.36rem 0.78rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .sats-mini {
    width: 58px;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 6px;
    color: var(--ink2);
    padding: 0.28rem 0.4rem;
    font-size: var(--text-sm);
    text-align: right;
  }

  .sub-bar {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .sub-in,
  .sub-sel {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.4rem 0.68rem;
    font-size: var(--text-sm);
  }
  .sub-in {
    flex: 1;
    min-width: 160px;
  }
  .sub-sel {
    max-width: 190px;
  }
  .sub-btn {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink2);
    padding: 0.36rem 0.72rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .sub-btn:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .sub-btn.accent {
    border-color: var(--amber-line);
    color: var(--amber);
  }

  .quiet-tabs {
    display: flex;
    align-items: center;
    gap: 1rem;
    padding: 0.15rem 0.2rem;
    overflow-x: auto;
    scrollbar-width: none;
  }
  .quiet-tabs button {
    background: none;
    border: 0;
    padding: 0.2rem 0;
    color: var(--mut2);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
  }
  .quiet-tabs button.on {
    color: var(--ink);
    font-weight: 600;
  }

  /* Clean readable Memory rows (full thought readable on the left — never duplicated on the right!) */
  .rows {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .mem-row {
    position: relative;
    width: 100%;
    padding: 0.78rem 0.85rem;
    border: 0;
    border-radius: 9px;
    background: transparent;
    color: var(--ink);
    text-align: left;
    cursor: pointer;
    transition: background-color 120ms var(--ease);
  }
  .mem-row:hover,
  .mem-row.active {
    background: var(--surf);
  }
  .mem-row.active::before,
  .row.active::before {
    content: '';
    position: absolute;
    left: 0;
    top: 9px;
    bottom: 9px;
    width: 2.5px;
    border-radius: 2px;
    background: var(--amber);
  }
  .mr-main {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .mr-txt {
    font-size: var(--text-body);
    line-height: 1.5;
    color: var(--ink);
    display: -webkit-box;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .mr-txt.dim {
    color: var(--ink2);
  }
  .mr-sub {
    display: flex;
    align-items: center;
    gap: 0.42rem;
    font-size: var(--text-sm);
    color: var(--mut2);
    flex-wrap: wrap;
  }
  .lock-ico {
    vertical-align: -2px;
    margin-right: 4px;
    color: var(--mut2);
  }

  /* Market Storefront Shelf Cards */
  .card-grid {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .shelf-card {
    width: 100%;
    padding: 0.95rem 1.05rem;
    border-radius: var(--radius-lg);
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--ink);
    text-align: left;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.48rem;
    transition: border-color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .shelf-card:hover {
    border-color: var(--line2);
  }
  .shelf-card.active {
    border-color: var(--amber-line);
    background: var(--surf2);
  }
  .sc-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
  }
  .sc-title {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    font-size: 15px;
  }
  .sc-price {
    font-size: var(--text-body);
    font-weight: 700;
    color: var(--amber);
    white-space: nowrap;
  }
  .sc-meta {
    display: flex;
    flex-wrap: wrap;
    gap: 0.3rem 0.75rem;
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .sc-tags {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
  }
  .sc-tags span {
    font-size: var(--text-sm);
    color: var(--ink2);
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.08rem 0.45rem;
  }
  .sc-earned {
    font-size: var(--text-sm);
    font-weight: 500;
  }

  .row {
    position: relative;
    width: 100%;
    display: flex;
    align-items: center;
    gap: 0.65rem;
    padding: 0.68rem 0.75rem;
    border: 0;
    border-radius: 8px;
    background: transparent;
    color: var(--ink);
    text-align: left;
    cursor: pointer;
    transition: background-color 120ms var(--ease);
  }
  .row:hover,
  .row.active {
    background: var(--surf);
  }
  .dot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .dot.ok {
    background: var(--ok);
  }
  .dot.amber {
    background: var(--amber);
  }
  .dot.bad {
    background: var(--bad);
  }
  .row-txt {
    flex: 1;
    min-width: 0;
    font-size: var(--text-body);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .row-end {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    flex-shrink: 0;
  }
  .cue {
    font-size: var(--text-sm);
    color: var(--mut2);
    white-space: nowrap;
  }
  .cue.ok {
    color: var(--ok);
  }
  .cue.amber {
    color: var(--amber);
  }

  .empty {
    padding: 3rem 1rem;
    text-align: center;
    color: var(--mut);
    font-size: var(--text-body);
  }

  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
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

  @media (max-width: 900px) {
    .split {
      grid-template-columns: 1fr;
      padding: 1rem 1rem 2.5rem;
    }
    .list-col {
      padding-right: 0;
      border-right: 0;
      min-height: 0;
    }
  }
</style>
