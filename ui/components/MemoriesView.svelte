<script lang="ts">
  import type {
    CapsuleInspectResult,
    DockClient,
    FeedFragment,
    MemoryDrawerTab,
    NavTab,
    PulseSignal,
    Receipt,
    RepoTreeEntry,
    State,
    VerifyReceiptPayload
  } from '../lib/types'
  import { operatorJSON, postJSON } from '../lib/api'
  import { agoUnix, bytesToBase64, decodeInline, firstLine, fmtBytes, fmtCompactSats, fmtSats, prettyMemoryName, shortSha } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface IngestPreviewFile {
    path: string
    size: number
    estimatedChunks: number
  }
  interface IngestBlockedFile {
    path: string
    reason: string
  }
  interface IngestResult {
    ok: boolean
    repo: string
    scannedFiles: number
    totalBytes: number
    createdFragments: number
    redactedPii?: number
    previews?: IngestPreviewFile[]
    blockedFiles?: IngestBlockedFile[]
    truthNote?: string
  }

  interface Props {
    s: State
    live: boolean
    pulse: PulseSignal | null
    marketEnabled?: boolean
    dockedApps?: DockClient[]
    initialVerifyToken?: string
    memoriesTabRequest?: { listTab: 'memories' | 'receipts'; seq: number } | null
    incomingFiles?: File[]
    incomingCapsule?: File | null
    incomingReceiptFile?: File | null
    onClearVerifyToken: () => void
    onClearIncoming: () => void
    onNavigate: (t: NavTab) => void
    onOpenRepo: (repo: string, path?: string, tab?: MemoryDrawerTab) => void
    onSellMemory: (repo: string) => void
    onInspectMemory: (m: FeedFragment) => void
    onInspectReceipt: (r: Receipt) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    live,
    marketEnabled = false,
    dockedApps = [],
    initialVerifyToken = '',
    memoriesTabRequest = null,
    incomingFiles = [],
    incomingCapsule = null,
    incomingReceiptFile = null,
    onClearVerifyToken,
    onClearIncoming,
    onNavigate,
    onOpenRepo,
    onSellMemory,
    onInspectMemory,
    onInspectReceipt,
    onRefresh,
    onToast
  }: Props = $props()

  let addOpen = $state(false)
  let addTab = $state<'note' | 'files' | 'source' | 'watch' | 'capsule'>('note')
  let listTab = $state<'memories' | 'receipts'>('memories')
  let filterText = $state('')
  let onboardingDismissed = $state(false)

  try {
    onboardingDismissed = localStorage.getItem('nektar-onboarding-dismissed') === '1'
  } catch {}

  function dismissOnboarding() {
    onboardingDismissed = true
    try {
      localStorage.setItem('nektar-onboarding-dismissed', '1')
    } catch {}
  }

  // Omnibox (Ask OR Verify nektarr1.* / nektarx1.*)
  let omniInput = $state('')
  let askScope = $state('')
  let busy = $state(false)
  let verifyResult = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let barError = $state('')

  // Quick note composer
  let saveText = $state('')
  let saveMemory = $state('notes')
  let saveBusy = $state(false)
  let saveErr = $state('')

  // Import files / URL / Watch Git repo
  let pickedFiles = $state<File[]>([])
  let sourceInput = $state('')
  let targetRepo = $state('')
  let scrubPrivate = $state(true)
  let watchDir = $state('.')
  let importBusy = $state(false)
  let importErr = $state('')
  let importPreview = $state<IngestResult | null>(null)
  let filePickerEl = $state<HTMLInputElement | null>(null)

  // .nkt Capsule Inspector
  let capFile = $state<File | null>(null)
  let capLoading = $state(false)
  let capBusy = $state(false)
  let capErr = $state('')
  let capResult = $state<CapsuleInspectResult | null>(null)
  let capBase64 = $state('')
  let capTarget = $state('')
  let capSelectedEntry = $state<RepoTreeEntry | null>(null)
  let capsulePickerEl = $state<HTMLInputElement | null>(null)
  let receiptPickerEl = $state<HTMLInputElement | null>(null)

  let lastMemoriesTabSeq = 0
  $effect(() => {
    if (memoriesTabRequest && memoriesTabRequest.seq !== lastMemoriesTabSeq) {
      lastMemoriesTabSeq = memoriesTabRequest.seq
      listTab = memoriesTabRequest.listTab
    }
  })

  $effect(() => {
    if (initialVerifyToken) {
      omniInput = initialVerifyToken
      onClearVerifyToken()
      void runVerify(initialVerifyToken)
    }
  })

  $effect(() => {
    if (incomingFiles.length > 0) {
      addOpen = true
      addTab = 'files'
      pickedFiles = [...incomingFiles]
      importPreview = null
      importErr = ''
      onClearIncoming()
    }
  })

  $effect(() => {
    if (incomingReceiptFile) {
      const f = incomingReceiptFile
      onClearIncoming()
      void runVerifyBundleFile(f)
    }
  })

  $effect(() => {
    if (incomingCapsule) {
      const f = incomingCapsule
      onClearIncoming()
      addOpen = true
      addTab = 'capsule'
      void inspectCapsule(f)
    }
  })

  const isVerifyMode = $derived.by(() => {
    const t = omniInput.trim().replace(/^#/, '')
    return t.startsWith('nektarr1.') || t.startsWith('nektarx1.')
  })

  const dockedCount = $derived(dockedApps.filter((c) => c.docked).length)
  const receiptCount = $derived((s.receipts?.list ?? []).length)
  const isFunded = $derived(Boolean(s.treasury.funded || s.treasury.walletMode === 'client'))
  const allStepsDone = $derived(dockedCount > 0 && receiptCount > 0 && isFunded)
  const showOnboarding = $derived(!onboardingDismissed && !allStepsDone)

  type MemoryItem = {
    id: string
    name: string
    preview: string
    count: number
    receiptCount: number
    anchored: boolean
    updatedAt: number
    priceSats?: number
    hasRepo: boolean
    latestFrag?: FeedFragment
  }

  const memories = $derived.by<MemoryItem[]>(() => {
    const map = new Map<string, MemoryItem>()
    const priceByShard = new Map<string, number>()
    for (const m of s.market ?? []) {
      if (m.active && (m.priceSats ?? 0) > 0) priceByShard.set(m.shard, m.priceSats ?? 0)
    }
    const localReceiptCount = new Map<string, number>()
    for (const r of s.receipts?.list ?? []) {
      for (const sh of new Set(r.shards)) {
        localReceiptCount.set(sh, (localReceiptCount.get(sh) ?? 0) + 1)
      }
    }

    function isInternalCommitMsg(msg: string): boolean {
      const m = msg.trim().toLowerCase()
      return !m || m.startsWith('lattice: encrypted commit') || m.startsWith('auto-commit')
    }

    for (const r of s.repos ?? []) {
      map.set(r.repo, {
        id: r.repo,
        name: prettyMemoryName(r.repo),
        preview: firstLine(r.latestMessage || '', 130),
        count: Math.max(r.fragmentCount || 0, r.fileCount || 0, r.commitCount || 0),
        receiptCount: Math.max(r.receiptCount || 0, localReceiptCount.get(r.repo) || 0),
        anchored: (r.anchorCount || 0) > 0,
        updatedAt: r.updatedAt || 0,
        priceSats: priceByShard.get(r.repo),
        hasRepo: true
      })
    }

    for (const f of s.feed ?? []) {
      const existing = map.get(f.shard)
      const fragPreview = firstLine(f.text, 130)
      if (!existing) {
        map.set(f.shard, {
          id: f.shard,
          name: prettyMemoryName(f.shard),
          preview: fragPreview,
          count: 1,
          receiptCount: localReceiptCount.get(f.shard) || 0,
          anchored: Boolean(f.anchorTxid || f.settled),
          updatedAt: f.createdAt || 0,
          priceSats: priceByShard.get(f.shard),
          hasRepo: false,
          latestFrag: f
        })
      } else {
        const prevFragPreview = existing.latestFrag ? firstLine(existing.latestFrag.text, 130) : ''
        const isNewer = !existing.latestFrag || f.seq > existing.latestFrag.seq
        if (isNewer) {
          existing.latestFrag = f
          if (fragPreview && (isInternalCommitMsg(existing.preview) || existing.preview === prevFragPreview)) {
            existing.preview = fragPreview
          }
        }
        if (fragPreview && isInternalCommitMsg(existing.preview)) existing.preview = fragPreview
        if (f.anchorTxid || f.settled) existing.anchored = true
        if ((f.createdAt || 0) > existing.updatedAt) existing.updatedAt = f.createdAt || 0
      }
    }

    const q = filterText.trim().toLowerCase()
    return Array.from(map.values())
      .filter((m) => !q || `${m.id} ${m.name} ${m.preview}`.toLowerCase().includes(q))
      .sort((a, b) => b.updatedAt - a.updatedAt)
  })

  const receipts = $derived.by(() => {
    const q = filterText.trim().toLowerCase()
    return (s.receipts?.list ?? []).filter(
      (r) => !q || `${r.answer ?? ''} ${r.shards.join(' ')} ${r.token ?? ''}`.toLowerCase().includes(q)
    )
  })

  const watchedRepos = $derived(s.watchedRepos ?? [])
  const capEntries = $derived(capResult?.tree?.entries ?? [])
  const capActiveBlob = $derived(capSelectedEntry && capResult?.blobs ? capResult.blobs[capSelectedEntry.blobHash] : null)

  async function runOmnibox(e?: Event) {
    e?.preventDefault()
    const q = omniInput.trim()
    if (!q || busy) return
    const clean = q.replace(/^#/, '')
    if (clean.startsWith('nektarr1.') || clean.startsWith('nektarx1.')) {
      await runVerify(clean)
      return
    }
    await runAsk(q)
  }

  async function runAsk(q: string) {
    busy = true
    barError = ''
    verifyResult = null
    try {
      const recPayload: Record<string, unknown> = { query: q, limit: 4 }
      if (askScope) recPayload.shard = askScope
      const rec = await postJSON<{
        items?: Array<{ shard: string; seq: number; text?: string }>
        results?: Array<{ shard: string; seq: number; text?: string }>
      }>('/v1/tools/recall', recPayload)
      if (!rec.ok) {
        barError = rec.data.error ?? `Recall failed (${rec.status})`
        return
      }
      const hits = (rec.data.items ?? rec.data.results ?? []).filter((h) => h && h.text)
      if (!hits.length) {
        barError = 'No matching facts in your Memories yet. Click + Add above to save a note or import files.'
        return
      }
      const claims = hits.slice(0, 2).map((h) => {
        const snippet = firstLine(h.text, 220)
        return {
          text: snippet,
          cites: [{ shard: h.shard, seq: h.seq }],
          quotes: [{ quote: snippet, shard: h.shard, seq: h.seq }]
        }
      })
      const ga = await postJSON<{ receiptToken?: string; verifyUrl?: string }>('/v1/tools/groundedAnswer', { claims })
      if (!ga.ok || !ga.data.receiptToken) {
        barError = ga.data.error ?? 'Answer could not be cryptographically grounded.'
        return
      }
      await runVerify(ga.data.receiptToken, ga.data.verifyUrl ?? '')
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function runVerify(rawToken: string, knownUrl = '') {
    const tok = rawToken.trim().replace(/^#/, '')
    if (!tok) return
    busy = true
    barError = ''
    try {
      const r = await fetch('/v1/verify', {
        method: 'POST',
        headers: { 'content-type': 'application/json', accept: 'application/json' },
        body: JSON.stringify({ token: tok })
      })
      const data = (await r.json().catch(() => ({}))) as VerifyReceiptPayload & { error?: string }
      if (!r.ok && data.error) {
        barError = data.error
        return
      }
      verifyResult = { data, token: tok, url: knownUrl || data.receipt?.verifyUrl || `/verify#${encodeURIComponent(tok)}` }
    } catch (e) {
      barError = String(e)
    } finally {
      busy = false
    }
  }

  async function runVerifyBundleFile(file: File) {
    busy = true
    barError = ''
    try {
      const rawText = await file.text()
      const r = await fetch('/v1/verify/bundle', {
        method: 'POST',
        headers: { 'content-type': 'application/json', accept: 'application/json' },
        body: rawText
      })
      const j = (await r.json().catch(() => ({}))) as {
        ok?: boolean
        verdict?: string
        reason?: string
        error?: string
        receiptToken?: string
        answer?: string
        truthNote?: string
        citations?: Array<{
          shard: string
          seq: number
          anchorTxId?: string
          blockHeight?: number
          unanchoredDraft?: boolean
          preview?: string
        }>
      }
      if (!r.ok && j.error) {
        barError = j.error
        return
      }
      const cites = j.citations ?? []
      const payload: VerifyReceiptPayload = {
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
          matchedQuote: c.preview,
          settled: Boolean(c.blockHeight && c.blockHeight > 0),
          anchorTxid: c.anchorTxId
        })),
        receipt: {
          answer: j.answer,
          token: j.receiptToken
        }
      }
      verifyResult = {
        data: payload,
        token: j.receiptToken ?? '',
        url: j.receiptToken ? `/verify#${encodeURIComponent(j.receiptToken)}` : '/verify'
      }
    } catch (e) {
      barError = String(e)
    } finally {
      busy = false
    }
  }

  async function runSave(e?: Event) {
    e?.preventDefault()
    const text = saveText.trim()
    const mem = saveMemory.trim().toLowerCase().replace(/[^a-z0-9._/-]+/g, '-') || 'notes'
    if (!text || saveBusy) return
    saveBusy = true
    saveErr = ''
    try {
      const r = await postJSON('/v1/tools/remember', {
        shard: mem,
        text,
        autoAnchor: s.treasury.funded
      })
      if (!r.ok) {
        saveErr = r.data.error ?? `Could not save note (${r.status})`
        return
      }
      saveText = ''
      addOpen = false
      onToast(s.treasury.funded ? `Saved & anchored to ${mem}` : `Saved locally to ${mem}`)
      await onRefresh()
    } finally {
      saveBusy = false
    }
  }

  async function sha256Hex(buf: ArrayBuffer): Promise<string> {
    if (!crypto?.subtle) return ''
    const dig = await crypto.subtle.digest('SHA-256', buf)
    return Array.from(new Uint8Array(dig)).map((b) => b.toString(16).padStart(2, '0')).join('')
  }

  async function runIngest(dryRun: boolean) {
    importBusy = true
    importErr = ''
    try {
      const payload: Record<string, unknown> = {
        dryRun,
        scrubPrivate,
        autoAnchor: !dryRun && s.treasury.funded
      }
      if (targetRepo.trim()) payload.repo = targetRepo.trim()

      if (addTab === 'files') {
        if (pickedFiles.length === 0) {
          importErr = 'Select or drop at least one Markdown, text, JSON, or code file.'
          return
        }
        const docs: Array<{ path: string; sourceSha256?: string; markdown: string; mediaType?: string }> = []
        for (const f of pickedFiles.slice(0, 32)) {
          const buf = await f.arrayBuffer()
          const txt = new TextDecoder('utf-8', { fatal: false }).decode(buf)
          if (!txt.trim()) continue
          docs.push({ path: f.name, sourceSha256: (await sha256Hex(buf)) || undefined, markdown: txt, mediaType: f.type || 'text/plain' })
        }
        if (docs.length === 0) {
          importErr = 'Selected files appear empty or non-UTF-8.'
          return
        }
        payload.extractedDocs = docs
      } else {
        if (!sourceInput.trim()) {
          importErr = 'Enter an https:// URL or local folder path.'
          return
        }
        payload.source = sourceInput.trim()
      }

      const res = await operatorJSON<IngestResult>('POST', '/v1/tools/ingest', payload, 'Import into Memory')
      if (!res) return
      if (!res.ok) {
        importErr = res.data.error ?? `Import failed (${res.status})`
        return
      }
      if (dryRun) {
        importPreview = res.data
      } else {
        const repo = res.data.repo
        onToast(`Imported ${res.data.createdFragments} chunks into ${repo}`)
        addOpen = false
        pickedFiles = []
        importPreview = null
        await onRefresh()
        if (repo) onOpenRepo(repo, undefined, 'files')
      }
    } finally {
      importBusy = false
    }
  }

  async function runWatch(dir: string, unwatch = false) {
    importBusy = true
    importErr = ''
    try {
      const res = await operatorJSON<{ stats?: { shard: string; filesIndexed: number; symbolsIndexed: number } }>(
        'POST',
        '/v1/tools/watchWorkspace',
        { dir: dir.trim() || '.', unwatch },
        unwatch ? 'Unwatch Git repository' : 'Index & watch Git repository'
      )
      if (!res) return
      if (!res.ok) {
        importErr = res.data.error ?? `Workspace action failed (${res.status})`
        return
      }
      onToast(unwatch ? `Unwatched ${dir}` : `Watching ${res.data.stats?.shard ?? dir}`)
      await onRefresh()
      if (!unwatch && res.data.stats?.shard) {
        addOpen = false
        onOpenRepo(res.data.stats.shard, undefined, 'files')
      }
    } finally {
      importBusy = false
    }
  }

  async function inspectCapsule(f: File) {
    capFile = f
    capLoading = true
    capErr = ''
    capResult = null
    capSelectedEntry = null
    try {
      const bytes = new Uint8Array(await f.arrayBuffer())
      capBase64 = bytesToBase64(bytes)
      const r = await fetch('/v1/capsules/inspect', {
        method: 'POST',
        headers: { 'content-type': 'application/octet-stream' },
        body: bytes
      })
      const data = (await r.json().catch(() => ({}))) as CapsuleInspectResult & { error?: string }
      if (!r.ok) {
        capErr = data.error ?? `Could not decode capsule (${r.status})`
        return
      }
      capResult = data
      capTarget = data.repo || 'imported-capsule'
    } catch (e) {
      capErr = String(e)
    } finally {
      capLoading = false
    }
  }

  async function importCapsule(mergeIntoMain: boolean) {
    if (!capResult?.verification?.ok || !capBase64 || capBusy || !capTarget.trim()) return
    capBusy = true
    try {
      const clean = capTarget.trim()
      const r = await operatorJSON(
        'POST',
        '/v1/capsules/import',
        { capsuleBase64: capBase64, targetRepo: clean, targetBranch: capResult.branch || 'main', mergeIntoMain },
        `Import capsule into ${clean}`
      )
      if (!r) return
      if (!r.ok) {
        onToast(r.data.error ?? `Import failed (${r.status})`, true)
        return
      }
      onToast(`Imported capsule into ${clean}`)
      addOpen = false
      capFile = null
      capResult = null
      await onRefresh()
      onOpenRepo(clean, undefined, 'files')
    } finally {
      capBusy = false
    }
  }

  function openMemoryItem(m: MemoryItem, tab: MemoryDrawerTab = 'files') {
    if (m.hasRepo) onOpenRepo(m.id, undefined, tab)
    else if (m.latestFrag) onInspectMemory(m.latestFrag)
  }

  function triggerQuickProof() {
    omniInput = 'What is Nektar?'
    void runAsk('What is Nektar?')
  }
</script>

<input
  bind:this={capsulePickerEl}
  type="file"
  accept=".nkt,application/octet-stream"
  class="hidden"
  onchange={(e) => {
    const inp = e.currentTarget as HTMLInputElement
    const f = inp.files?.[0] ?? null
    inp.value = ''
    if (f) {
      addOpen = true
      addTab = 'capsule'
      void inspectCapsule(f)
    }
  }}
/>

<div class="page">
  <header class="head">
    <div>
      <h1>Memories</h1>
      <p class="sub">Local Git-versioned knowledge notebooks shared across AI tools — anchored on BSV and cited with verifiable Receipts.</p>
    </div>
    <div class="head-acts">
      <button
        type="button"
        class="btn-pri"
        onclick={() => {
          addOpen = !addOpen
        }}
      >
        {addOpen ? 'Close' : '+ Add'}
      </button>
    </div>
  </header>

  <!-- Compact 1-row Live Status Strip (replaces OverviewView) -->
  <section class="status-strip" aria-label="Node status summary">
    <span class="st-chip">
      <span class="st-dot" class:off={!live}></span>
      <strong class="num">{memories.length}</strong> {memories.length === 1 ? 'Memory' : 'Memories'}
    </span>
    <button type="button" class="st-chip click" onclick={() => (listTab = 'receipts')}>
      <strong class="num amber">{receiptCount}</strong> {receiptCount === 1 ? 'Receipt' : 'Receipts'}
    </button>
    <button type="button" class="st-chip click" onclick={() => onNavigate('apps')}>
      <strong class="num" class:ok={dockedCount > 0}>{dockedCount}</strong> AI {dockedCount === 1 ? 'app' : 'apps'}
    </button>
    <button type="button" class="st-chip click" onclick={() => onNavigate('wallet')}>
      {#if s.treasury.walletMode === 'client'}
        <strong class="ok">BSV Desktop</strong>
      {:else}
        <strong class="num">{fmtCompactSats(s.treasury.sats)}</strong> sats
      {/if}
    </button>
    <button type="button" class="st-chip click" onclick={() => onNavigate('settings')}>
      <strong class="num">{s.net.hosts?.length ?? 0}</strong> {(s.net.hosts?.length ?? 0) === 1 ? 'Hub' : 'Hubs'}
    </button>
  </section>

  <!-- Dismissible First-Run Onboarding Checklist (auto-hides once complete) -->
  {#if showOnboarding}
    <section class="onboard" aria-label="Quick start checklist">
      <div class="ob-head">
        <div>
          <strong>Get started in 3 steps</strong>
          <span class="ob-flow">Memory (saved facts) → BSV Anchor (timestamp) → Receipt (signed AI citation)</span>
        </div>
        <button type="button" class="ob-x" onclick={dismissOnboarding} aria-label="Dismiss checklist">✕</button>
      </div>
      <div class="ob-steps">
        <button type="button" class="ob-step" class:done={dockedCount > 0} onclick={() => onNavigate('apps')}>
          <span class="ob-chk">{dockedCount > 0 ? '✓' : '1'}</span>
          <span>{dockedCount > 0 ? `${dockedCount} AI app${dockedCount === 1 ? '' : 's'} connected` : 'Connect Claude, Cursor, or Codex'}</span>
        </button>
        <button type="button" class="ob-step" class:done={receiptCount > 0} onclick={triggerQuickProof}>
          <span class="ob-chk">{receiptCount > 0 ? '✓' : '2'}</span>
          <span>{receiptCount > 0 ? 'First Receipt verified' : 'Run a 0-sat verified answer'}</span>
        </button>
        <button type="button" class="ob-step" class:done={isFunded} onclick={() => onNavigate('wallet')}>
          <span class="ob-chk">{isFunded ? '✓' : '3'}</span>
          <span>{isFunded ? 'Wallet ready for anchoring' : 'Optional: fund wallet for BSV anchoring'}</span>
        </button>
      </div>
    </section>
  {/if}

  <!-- Unified + Add Composer (Note | Files | URL | Watch Git | Inspect .nkt) -->
  {#if addOpen}
    <section class="inline-panel" aria-label="Add to Memories">
      <div class="ip-head">
        <div class="seg" role="tablist">
          <button type="button" class:on={addTab === 'note'} onclick={() => (addTab = 'note')}>Quick note</button>
          <button type="button" class:on={addTab === 'files'} onclick={() => { addTab = 'files'; importPreview = null }}>
            Files {pickedFiles.length > 0 ? `(${pickedFiles.length})` : ''}
          </button>
          <button type="button" class:on={addTab === 'source'} onclick={() => { addTab = 'source'; importPreview = null }}>URL / Folder</button>
          <button type="button" class:on={addTab === 'watch'} onclick={() => { addTab = 'watch'; importPreview = null }}>
            Watch Git {watchedRepos.length > 0 ? `(${watchedRepos.length})` : ''}
          </button>
          <button type="button" class:on={addTab === 'capsule'} onclick={() => { addTab = 'capsule'; if (!capFile) capsulePickerEl?.click() }}>
            Inspect .nkt
          </button>
        </div>
        <button type="button" class="close-txt" onclick={() => (addOpen = false)}>Close</button>
      </div>

      {#if addTab === 'note'}
        <form class="save-form" onsubmit={runSave}>
          <textarea
            class="save-ta"
            rows="3"
            bind:value={saveText}
            placeholder="Write a fact, decision, or runbook note for all connected AI tools to share…"
            disabled={saveBusy}
          ></textarea>
          <div class="save-foot">
            <label class="mem-field">
              <span>Memory</span>
              <input type="text" class="sm-in" bind:value={saveMemory} placeholder="notes" disabled={saveBusy} />
            </label>
            <button type="submit" class="btn-pri" disabled={saveBusy || !saveText.trim()}>
              {saveBusy ? 'Saving…' : s.treasury.funded ? 'Save & anchor' : 'Save locally'}
            </button>
          </div>
          {#if saveErr}<p class="bar-err">{saveErr}</p>{/if}
        </form>
      {:else if addTab === 'files' || addTab === 'source'}
        {#if addTab === 'files'}
          <input
            bind:this={filePickerEl}
            type="file"
            multiple
            accept=".md,.txt,.json,.yaml,.yml,.csv,.ts,.js,.go,.py,.rs,.svelte,.html,.sql"
            class="hidden"
            onchange={(e) => {
              const list = Array.from((e.currentTarget as HTMLInputElement).files ?? [])
              if (list.length > 0) {
                pickedFiles = list
                importPreview = null
              }
            }}
          />
          <button type="button" class="drop-box" onclick={() => filePickerEl?.click()}>
            {#if pickedFiles.length === 0}
              <strong>Choose or drop Markdown, JSON, Notes, or Code files</strong>
              <span>Structural ~400-word chunking with fail-closed secret scrubbing</span>
            {:else}
              <strong>{pickedFiles.length} file{pickedFiles.length === 1 ? '' : 's'} ready</strong>
              <span>{pickedFiles.map((f) => f.name).slice(0, 4).join(', ')}{pickedFiles.length > 4 ? '…' : ''}</span>
            {/if}
          </button>
        {:else}
          <input
            type="text"
            class="main-in"
            bind:value={sourceInput}
            placeholder="https://docs.example.com/guide  or  ~/Documents/notes"
            oninput={() => (importPreview = null)}
          />
        {/if}

        <div class="save-foot">
          <div class="opts">
            <input type="text" class="sm-in" bind:value={targetRepo} placeholder="Target memory (optional)" />
            <label class="chk">
              <input type="checkbox" bind:checked={scrubPrivate} />
              <span>Scrub PII &amp; block secrets</span>
            </label>
          </div>
          <div class="head-acts">
            <button type="button" class="btn-sec" disabled={importBusy} onclick={() => void runIngest(true)}>
              {importBusy ? 'Scanning…' : 'Dry-run preview'}
            </button>
            <button type="button" class="btn-pri" disabled={importBusy} onclick={() => void runIngest(false)}>
              {importBusy ? 'Importing…' : 'Import'}
            </button>
          </div>
        </div>
        {#if importPreview}
          <div class="prev-box">
            <span><strong>{importPreview.scannedFiles}</strong> files · <strong>{Math.max(1, Math.round(importPreview.totalBytes / 1024))} KB</strong> · <strong>{importPreview.createdFragments || importPreview.previews?.reduce((a, p) => a + (p.estimatedChunks || 1), 0) || 0}</strong> chunks</span>
            {#if importPreview.redactedPii}<span class="amber">{importPreview.redactedPii} PII redacted</span>{/if}
            {#if importPreview.blockedFiles?.length}
              <span class="bad">Blocked {importPreview.blockedFiles.length} secret-bearing file(s)</span>
            {/if}
          </div>
        {/if}
        {#if importErr}<p class="bar-err">{importErr}</p>{/if}
      {:else if addTab === 'watch'}
        <div class="ask-form">
          <input type="text" class="main-in" bind:value={watchDir} placeholder=". or /path/to/git-repo" />
          <button type="button" class="btn-pri" disabled={importBusy} onclick={() => void runWatch(watchDir, false)}>
            {importBusy ? 'Indexing…' : 'Index & watch'}
          </button>
        </div>
        {#if watchedRepos.length > 0}
          <div class="wlist">
            {#each watchedRepos as wr (wr.rootPath)}
              <div class="witem">
                <button type="button" class="wjump" onclick={() => onOpenRepo(wr.shard, undefined, 'files')}>
                  <code class="mono">{wr.shard}</code>
                  <span class="mut sm-txt">{wr.rootPath} · {shortSha(wr.headCommit)}</span>
                </button>
                <button type="button" class="row-btn" disabled={importBusy} onclick={() => void runWatch(wr.rootPath, true)}>Unwatch</button>
              </div>
            {/each}
          </div>
        {/if}
        {#if importErr}<p class="bar-err">{importErr}</p>{/if}
      {:else}
        {#if !capFile}
          <button type="button" class="drop-box" onclick={() => capsulePickerEl?.click()}>
            <strong>Choose or drop a .nkt Capsule file</strong>
            <span>Offline SPV + signature verification before importing into a Memory</span>
          </button>
        {:else}
          <div class="ip-head">
            <div>
              <strong>{capFile.name}</strong>
              {#if capResult}
                <span class="sm-txt" class:ok={capResult.verification?.ok} class:bad={!capResult.verification?.ok}>
                  · {capResult.verification?.ok
                    ? `Verified offline (${capResult.verification.commitsVerified} rev, ${capResult.verification.anchorsVerified} anchors)`
                    : capResult.verification?.reason || 'Verification failed'}
                </span>
              {/if}
            </div>
            <button type="button" class="close-txt" onclick={() => capsulePickerEl?.click()}>Pick another</button>
          </div>
          {#if capLoading}
            <p class="mut sm-txt">Verifying Capsule signatures and Merkle proofs offline…</p>
          {:else if capErr}
            <p class="bar-err">{capErr}</p>
          {:else if capResult}
            {#if capSelectedEntry}
              <button type="button" class="close-txt" onclick={() => (capSelectedEntry = null)}>← Back to {capEntries.length} files</button>
              <pre class="cap-pre mono">{capActiveBlob ? decodeInline(capActiveBlob.inline) : '(Binary blob)'}</pre>
            {:else}
              <div class="cap-files">
                {#each capEntries.slice(0, 8) as e (e.path)}
                  <button type="button" class="cap-row" onclick={() => (capSelectedEntry = e)}>
                    <span class="mono">{e.path}</span>
                    <span class="mut num">{fmtBytes(e.size)}</span>
                  </button>
                {/each}
              </div>
            {/if}

            {#if capResult.verification?.ok}
              <div class="save-foot">
                <input type="text" class="sm-in" bind:value={capTarget} placeholder="Target memory name" />
                <div class="head-acts">
                  <button type="button" class="btn-sec" disabled={capBusy} onclick={() => void importCapsule(false)}>Import as copy</button>
                  <button type="button" class="btn-pri" disabled={capBusy} onclick={() => void importCapsule(true)}>
                    {capBusy ? 'Importing…' : 'Import & merge'}
                  </button>
                </div>
              </div>
            {/if}
          {/if}
        {/if}
      {/if}
    </section>
  {/if}

  <!-- Single Omnibox (Ask Memories OR paste nektarr1.* / nektarx1.* to verify) -->
  <section class="workspace" aria-label="Ask Memories or verify a Receipt">
    <form class="ask-form" onsubmit={runOmnibox}>
      <input
        type="text"
        class="main-in"
        class:mono={isVerifyMode}
        bind:value={omniInput}
        placeholder="Ask your Memories, or paste a nektarr1.* / nektarx1.* receipt to verify…"
        disabled={busy}
      />
      {#if !isVerifyMode && memories.length > 0}
        <select class="scope-sel" bind:value={askScope} aria-label="Filter memory scope">
          <option value="">All memories</option>
          {#each memories as m}
            <option value={m.id}>{m.name}</option>
          {/each}
        </select>
      {/if}
      <input
        bind:this={receiptPickerEl}
        type="file"
        accept=".json,application/json"
        style="display:none"
        onchange={(e) => {
          const f = (e.currentTarget as HTMLInputElement).files?.[0]
          if (f) void runVerifyBundleFile(f)
          ;(e.currentTarget as HTMLInputElement).value = ''
        }}
      />
      <button type="button" class="btn-sec" disabled={busy} onclick={() => receiptPickerEl?.click()} title="Verify a standalone .receipt.json bundle file">
        Verify .receipt.json
      </button>
      <button type="submit" class="btn-pri" disabled={busy || !omniInput.trim()}>
        {#if busy}
          {isVerifyMode ? 'Checking…' : 'Proving…'}
        {:else}
          {isVerifyMode ? 'Verify' : 'Ask'}
        {/if}
      </button>
    </form>

    {#if barError}<p class="bar-err">{barError}</p>{/if}

    {#if verifyResult}
      <ReceiptXRay
        data={verifyResult.data}
        token={verifyResult.token}
        verifyUrl={verifyResult.url}
        onOpenSource={(shard, path) => onOpenRepo(shard, path, 'files')}
        onDismiss={() => (verifyResult = null)}
        {onToast}
      />
    {/if}
  </section>

  <!-- Memories / All Receipts List -->
  <section class="list-sec">
    <div class="list-head">
      <div class="tabs" role="tablist">
        <button type="button" role="tab" aria-selected={listTab === 'memories'} class:on={listTab === 'memories'} onclick={() => (listTab = 'memories')}>
          Memories <span class="cnt num">{memories.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={listTab === 'receipts'} class:on={listTab === 'receipts'} onclick={() => (listTab = 'receipts')}>
          All Receipts <span class="cnt num">{receipts.length}</span>
        </button>
      </div>
      <input
        type="search"
        class="filter-in"
        bind:value={filterText}
        placeholder={listTab === 'memories' ? 'Filter memories…' : 'Filter receipts…'}
      />
    </div>
    <p class="list-sub">
      {#if listTab === 'memories'}
        Open any Memory to browse its files, version history, BSV Anchors, and AI Receipts that cited it.
      {:else}
        Signed citation slips proving AI answers quoted your Memories (<code>nektarr1.*</code>) or ran a Box (<code>nektarx1.*</code>). Click any source pill to inspect that Memory.
      {/if}
    </p>

    {#if listTab === 'memories'}
      {#if memories.length === 0}
        <div class="empty">
          <p>No Memories yet.</p>
          <span>Click + Add above to save a note or import files, or drop Markdown / .nkt files directly onto this window.</span>
        </div>
      {:else}
        <div class="rows">
          {#each memories as m (m.id)}
            <div class="row-item">
              <button type="button" class="row-main" onclick={() => openMemoryItem(m, 'files')}>
                <div class="row-top">
                  <span class="row-title">{m.name}</span>
                  <span class="row-meta">
                    <span class="num">{m.count} {m.count === 1 ? 'entry' : 'entries'}</span>
                    <span>·</span>
                    <span class:ok={m.anchored}>{m.anchored ? 'BSV Anchored ✓' : 'Local'}</span>
                    {#if m.receiptCount > 0}
                      <span>·</span>
                      <span class="amber num">{m.receiptCount} {m.receiptCount === 1 ? 'receipt' : 'receipts'}</span>
                    {/if}
                    {#if marketEnabled && m.priceSats}
                      <span>·</span>
                      <span class="amber num">{fmtSats(m.priceSats)} sats</span>
                    {/if}
                    {#if m.updatedAt}
                      <span>·</span>
                      <span>{agoUnix(m.updatedAt)}</span>
                    {/if}
                  </span>
                </div>
                {#if m.preview}
                  <p class="row-preview">{m.preview}</p>
                {/if}
              </button>
              <div class="row-acts">
                {#if m.hasRepo && m.receiptCount > 0}
                  <button type="button" class="row-btn rcp-btn" onclick={() => openMemoryItem(m, 'receipts')}>
                    Receipts ({m.receiptCount})
                  </button>
                {/if}
                {#if marketEnabled}
                  <button type="button" class="row-btn" onclick={() => onSellMemory(m.id)}>Sell</button>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    {:else}
      {#if receipts.length === 0}
        <div class="empty">
          <p>No Receipts issued yet.</p>
          <span>Ask a question above or ask any connected AI app to recall a Memory — Nektar will issue a signed citation slip tied to its source Memory.</span>
        </div>
      {:else}
        <div class="rows">
          {#each receipts as r (r.url || `${r.seq}-${r.at}`)}
            {@const isBoxRcp = (r.token ?? '').startsWith('nektarx1.')}
            <div class="row-item rcp-row">
              <div class="rcp-col">
                <button type="button" class="row-main" onclick={() => onInspectReceipt(r)}>
                  <div class="row-top">
                    <span class="row-title">
                      <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                      <span class="kind-pill" class:box={isBoxRcp}>{isBoxRcp ? 'Box Receipt' : 'Memory Receipt'}</span>
                      <span class="rcp-ans">{firstLine(r.answer || `Verified answer (${r.shards.map(prettyMemoryName).join(', ')})`, 105)}</span>
                    </span>
                    <span class="row-meta">
                      {#if r.sats && r.sats > 0}<span class="ok num">+{fmtSats(r.sats)} sats</span> · {/if}
                      <span class:ok={r.verdict === 'green' || r.anchored}>{r.anchored ? 'Anchored ✓' : 'Local'}</span>
                      {#if r.at}<span>· {agoUnix(Math.floor(r.at / 1000))}</span>{/if}
                    </span>
                  </div>
                </button>
                {#if r.shards.length > 0}
                  <div class="src-pills">
                    <span class="from-lbl">from</span>
                    {#each r.shards as sh}
                      <button type="button" class="src-pill" onclick={() => onOpenRepo(sh, undefined, 'files')}>
                        {prettyMemoryName(sh)} →
                      </button>
                    {/each}
                  </div>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    {/if}
  </section>
</div>

<style>
  .hidden { display: none; }
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 980px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }
  .head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
    flex-wrap: wrap;
  }
  h1 {
    margin: 0;
    font-size: var(--text-heading);
    font-weight: 700;
    letter-spacing: -0.025em;
  }
  .sub {
    margin: 0.25rem 0 0;
    color: var(--mut);
    max-width: 66ch;
  }
  .head-acts {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }

  /* Compact 1-row live status strip */
  .status-strip {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .st-chip {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    padding: 0.28rem 0.65rem;
    border-radius: 999px;
    background: var(--surf);
    border: 1px solid var(--line);
    color: var(--mut);
    font-size: 12.5px;
  }
  .st-chip strong { color: var(--ink); font-weight: 600; }
  .st-chip strong.ok { color: var(--ok); }
  .st-chip strong.amber { color: var(--amber); }
  .st-chip.click { cursor: pointer; transition: border-color 140ms var(--ease); }
  .st-chip.click:hover { border-color: var(--amber-line); color: var(--ink); }
  .st-dot { width: 6.5px; height: 6.5px; border-radius: 50%; background: var(--ok); }
  .st-dot.off { background: var(--bad); }

  /* Dismissible first-run checklist */
  .onboard {
    background: var(--surf);
    border: 1px solid var(--amber-line);
    border-radius: var(--radius-lg);
    padding: 0.85rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .ob-head {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.75rem;
  }
  .ob-head strong { font-size: var(--text-sm); color: var(--ink); margin-right: 0.65rem; }
  .ob-flow { font-size: 12px; color: var(--mut); }
  .ob-x {
    background: none;
    border: 0;
    color: var(--mut2);
    cursor: pointer;
    font-size: 13px;
    padding: 0.1rem 0.25rem;
  }
  .ob-x:hover { color: var(--ink); }
  .ob-steps {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.55rem;
  }
  .ob-step {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.55rem 0.7rem;
    border-radius: 9px;
    background: var(--bg);
    border: 1px solid var(--line);
    color: var(--ink2);
    font-size: 12.5px;
    text-align: left;
    cursor: pointer;
    transition: border-color 140ms var(--ease);
  }
  .ob-step:hover { border-color: var(--amber); color: var(--ink); }
  .ob-step.done { border-color: rgba(74, 222, 128, 0.35); color: var(--mut); }
  .ob-chk {
    width: 20px;
    height: 20px;
    border-radius: 999px;
    display: grid;
    place-items: center;
    font-size: 11px;
    font-weight: 700;
    flex-shrink: 0;
    background: var(--surf2);
    color: var(--amber);
  }
  .ob-step.done .ob-chk {
    background: rgba(74, 222, 128, 0.16);
    color: var(--ok);
  }

  .inline-panel {
    background: var(--surf);
    border: 1px solid var(--amber-line);
    border-radius: var(--radius-lg);
    padding: 1rem 1.15rem;
    display: flex;
    flex-direction: column;
    gap: 0.85rem;
  }
  .ip-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .close-txt {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    text-align: left;
  }
  .close-txt:hover { color: var(--amber); }
  .drop-box {
    border: 1.5px dashed var(--line2);
    border-radius: 10px;
    background: var(--bg);
    padding: 1.1rem 1rem;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.2rem;
    color: var(--ink);
    cursor: pointer;
    transition: border-color 140ms var(--ease);
  }
  .drop-box:hover { border-color: var(--amber); }
  .drop-box span { font-size: var(--text-sm); color: var(--mut); }
  .opts { display: flex; align-items: center; gap: 0.75rem; flex-wrap: wrap; }
  .chk { display: inline-flex; align-items: center; gap: 0.4rem; font-size: var(--text-sm); color: var(--ink2); cursor: pointer; }
  .chk input { accent-color: var(--amber); }
  .prev-box {
    display: flex;
    gap: 0.85rem;
    flex-wrap: wrap;
    padding: 0.65rem 0.85rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
    color: var(--ink2);
  }
  .wlist, .cap-files { display: flex; flex-direction: column; }
  .witem, .cap-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.52rem 0.4rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: none;
    color: var(--ink);
    font-size: var(--text-sm);
    text-align: left;
  }
  .cap-row { cursor: pointer; }
  .cap-row:hover { background: var(--surf2); }
  .wjump { background: none; border: 0; padding: 0; color: var(--ink); display: flex; gap: 0.5rem; align-items: baseline; cursor: pointer; }
  .wjump code { color: var(--ok); }
  .cap-pre {
    margin: 0;
    padding: 0.75rem;
    max-height: 220px;
    overflow: auto;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 12.5px;
    color: var(--ink2);
    white-space: pre-wrap;
  }
  .workspace {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
    padding: 0.9rem 1rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
  }
  .seg {
    display: inline-flex;
    flex-wrap: wrap;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 2px;
    gap: 2px;
  }
  .seg button {
    background: transparent;
    border: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    padding: 0.34rem 0.72rem;
    border-radius: 6px;
    cursor: pointer;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }
  .scope-sel {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink2);
    font-size: var(--text-sm);
    padding: 0.34rem 0.65rem;
    max-width: 170px;
  }
  .ask-form { display: flex; gap: 0.55rem; flex-wrap: wrap; }
  .main-in {
    flex: 1;
    min-width: 200px;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.6rem 0.85rem;
    font-size: var(--text-body);
  }
  .sm-in {
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.68rem;
    font-size: var(--text-sm);
    min-width: 210px;
  }
  .main-in:focus, .save-ta:focus, .sm-in:focus, .filter-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .save-form { display: flex; flex-direction: column; gap: 0.6rem; }
  .save-ta {
    width: 100%;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.65rem 0.85rem;
    font-size: var(--text-body);
    resize: vertical;
  }
  .save-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .mem-field { display: inline-flex; align-items: center; gap: 0.5rem; font-size: var(--text-sm); color: var(--mut); }
  .bar-err { margin: 0; color: var(--bad); font-size: var(--text-sm); }
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: 8px;
    padding: 0.52rem 1rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    flex-shrink: 0;
  }
  .btn-pri:hover:not(:disabled) { background: var(--amber-hi); }
  .btn-pri:disabled { opacity: 0.45; cursor: default; }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.44rem 0.82rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
  }
  .btn-sec:hover:not(:disabled) { border-color: var(--amber); color: var(--ink); }

  .list-sec { display: flex; flex-direction: column; gap: 0.75rem; }
  .list-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    border-bottom: 1px solid var(--line);
    padding-bottom: 0.6rem;
  }
  .tabs { display: flex; gap: 1.25rem; }
  .tabs button {
    background: none;
    border: 0;
    padding: 0.2rem 0 0.55rem;
    margin-bottom: -0.66rem;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    border-bottom: 2px solid transparent;
  }
  .tabs button.on { color: var(--ink); font-weight: 600; border-bottom-color: var(--amber); }
  .cnt { font-size: 12px; color: var(--mut2); }
  .filter-in {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.38rem 0.7rem;
    font-size: var(--text-sm);
    width: 220px;
  }
  .rows { display: flex; flex-direction: column; }
  .row-item {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.85rem 0.65rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: none;
    width: 100%;
    text-align: left;
    transition: background-color 140ms var(--ease);
  }
  .row-item:hover { background: var(--surf); }
  .row-main {
    flex: 1;
    min-width: 0;
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    color: inherit;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .row-top { display: flex; align-items: baseline; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  .row-title { font-weight: 600; color: var(--ink); display: inline-flex; align-items: center; gap: 0.45rem; }
  .row-meta { font-size: var(--text-sm); color: var(--mut); display: inline-flex; gap: 0.4rem; flex-wrap: wrap; }
  .row-preview { margin: 0; font-size: var(--text-sm); color: var(--mut); overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .row-acts { display: flex; gap: 0.4rem; flex-shrink: 0; }
  .row-btn {
    background: transparent;
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--mut);
    font-size: 12px;
    padding: 0.26rem 0.6rem;
    cursor: pointer;
  }
  .row-btn:hover { border-color: var(--amber); color: var(--ink); }
  .row-btn.rcp-btn { border-color: var(--amber-line); color: var(--amber); }
  .row-btn.rcp-btn:hover { background: var(--amber-soft); }
  .list-sub {
    margin: -0.25rem 0 0;
    font-size: 12.5px;
    color: var(--mut);
    line-height: 1.45;
  }
  .list-sub code {
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    font-size: 11.5px;
    color: var(--ink2);
  }
  .rcp-row { align-items: stretch; }
  .rcp-col {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .rcp-ans {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .kind-pill {
    font-size: 11px;
    font-weight: 600;
    padding: 0.1rem 0.44rem;
    border-radius: 999px;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    color: var(--amber);
    flex-shrink: 0;
  }
  .kind-pill.box {
    background: rgba(96, 165, 250, 0.12);
    border-color: rgba(96, 165, 250, 0.32);
    color: #93c5fd;
  }
  .src-pills {
    display: flex;
    align-items: center;
    gap: 0.38rem;
    flex-wrap: wrap;
    padding-left: 0.9rem;
  }
  .from-lbl { font-size: 11.5px; color: var(--mut2); }
  .src-pill {
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 999px;
    padding: 0.12rem 0.55rem;
    color: var(--ink2);
    font-size: 11.5px;
    font-weight: 500;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .src-pill:hover { border-color: var(--amber); color: var(--amber); }
  .rdot { width: 7px; height: 7px; border-radius: 50%; background: var(--amber); display: inline-block; flex-shrink: 0; }
  .rdot.ok { background: var(--ok); }
  .rdot.bad { background: var(--bad); }
  .empty { padding: 2.2rem 1rem; text-align: center; color: var(--mut); font-size: var(--text-sm); }
  .empty p { margin: 0 0 0.25rem; color: var(--ink); font-weight: 600; font-size: var(--text-body); }
  .sm-txt { font-size: var(--text-sm); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
  .mut { color: var(--mut); }

  @media (max-width: 720px) {
    .page { padding: 1.1rem 1rem 2rem; }
    .ob-steps { grid-template-columns: 1fr; }
  }
</style>
