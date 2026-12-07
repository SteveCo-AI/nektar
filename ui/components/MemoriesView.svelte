<script lang="ts">
  import type {
    CapsuleInspectResult,
    FeedFragment,
    MemoryDrawerTab,
    PulseSignal,
    Receipt,
    RepoTreeEntry,
    State,
    VerifyReceiptPayload
  } from '../lib/types'
  import { downloadReceiptBundle, operatorJSON, postJSON, proveReceiptBundle } from '../lib/api'
  import { agoUnix, bytesToBase64, decodeInline, firstLine, fmtBytes, fmtSats, prettyMemoryName, shortHash, shortSha } from '../lib/format'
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
    pulse: PulseSignal | null
    marketEnabled?: boolean
    initialVerifyToken?: string
    memoriesTabRequest?: { listTab: 'memories' | 'receipts'; seq: number } | null
    incomingFiles?: File[]
    incomingCapsule?: File | null
    incomingReceiptFile?: File | null
    onClearVerifyToken: () => void
    onClearIncoming: () => void
    onOpenRepo: (repo: string, path?: string, tab?: MemoryDrawerTab) => void
    onSellMemory: (repo: string) => void
    onInspectMemory: (m: FeedFragment) => void
    onInspectReceipt: (r: Receipt) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    marketEnabled = false,
    initialVerifyToken = '',
    memoriesTabRequest = null,
    incomingFiles = [],
    incomingCapsule = null,
    incomingReceiptFile = null,
    onClearVerifyToken,
    onClearIncoming,
    onOpenRepo,
    onSellMemory,
    onInspectMemory,
    onInspectReceipt,
    onRefresh,
    onToast
  }: Props = $props()

  let listTab = $state<'trail' | 'receipts'>('trail')
  let selectedMemory = $state('')
  let filterText = $state('')

  // Inline Remember composer
  let rememberInputEl = $state<HTMLInputElement | null>(null)
  let saveText = $state('')
  let saveMemory = $state('default')
  let customMemory = $state('')
  let saveBusy = $state(false)
  let saveErr = $state('')

  // Anchor now busy state
  let anchoring = $state(false)

  // Prove busy key ("shard#seq" or receipt token)
  let provingKey = $state('')

  // Inline Verify tray (nektarr1.* / nektarx1.* OR .receipt.json)
  let verifyOpen = $state(false)
  let verifyInput = $state('')
  let verifyBusy = $state(false)
  let verifyResult = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let verifyErr = $state('')
  let receiptPickerEl = $state<HTMLInputElement | null>(null)

  // Grounded Ask composer inside Receipts tab
  let askInput = $state('')
  let askScope = $state('')
  let askBusy = $state(false)
  let askErr = $state('')

  // Secondary Import drawer/panel (Files | URL / Folder | Watch Git | .nkt Capsule)
  let importOpen = $state(false)
  let importTab = $state<'files' | 'source' | 'watch' | 'capsule'>('files')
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

  let lastMemoriesTabSeq = 0
  $effect(() => {
    if (memoriesTabRequest && memoriesTabRequest.seq !== lastMemoriesTabSeq) {
      lastMemoriesTabSeq = memoriesTabRequest.seq
      listTab = memoriesTabRequest.listTab === 'receipts' ? 'receipts' : 'trail'
    }
  })

  $effect(() => {
    if (initialVerifyToken) {
      verifyOpen = true
      verifyInput = initialVerifyToken
      onClearVerifyToken()
      void runVerifyToken(initialVerifyToken)
    }
  })

  $effect(() => {
    if (incomingFiles.length > 0) {
      importOpen = true
      importTab = 'files'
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
      verifyOpen = true
      void runVerifyBundleFile(f)
    }
  })

  $effect(() => {
    if (incomingCapsule) {
      const f = incomingCapsule
      onClearIncoming()
      importOpen = true
      importTab = 'capsule'
      void inspectCapsule(f)
    }
  })

  type MemoryNotebook = {
    id: string
    name: string
    count: number
    anchored: boolean
    hasRepo: boolean
    updatedAt: number
    priceSats?: number
  }

  const notebooks = $derived.by<MemoryNotebook[]>(() => {
    const map = new Map<string, MemoryNotebook>()
    const priceByShard = new Map<string, number>()
    for (const m of s.market ?? []) {
      if (m.active && (m.priceSats ?? 0) > 0) priceByShard.set(m.shard, m.priceSats ?? 0)
    }
    for (const r of s.repos ?? []) {
      map.set(r.repo, {
        id: r.repo,
        name: prettyMemoryName(r.repo),
        count: Math.max(r.fragmentCount || 0, r.commitCount || 0),
        anchored: (r.anchorCount || 0) > 0,
        hasRepo: true,
        updatedAt: r.updatedAt || 0,
        priceSats: priceByShard.get(r.repo)
      })
    }
    for (const f of s.feed ?? []) {
      const existing = map.get(f.shard)
      if (!existing) {
        map.set(f.shard, {
          id: f.shard,
          name: prettyMemoryName(f.shard),
          count: 1,
          anchored: Boolean(f.anchorTxid || f.settled),
          hasRepo: false,
          updatedAt: f.createdAt || 0,
          priceSats: priceByShard.get(f.shard)
        })
      } else {
        if (f.anchorTxid || f.settled) existing.anchored = true
        if ((f.createdAt || 0) > existing.updatedAt) existing.updatedAt = f.createdAt || 0
      }
    }
    return Array.from(map.values()).sort((a, b) => b.updatedAt - a.updatedAt)
  })

  const memoryChoices = $derived.by(() => {
    const ids = new Set<string>(['default'])
    for (const nb of notebooks) ids.add(nb.id)
    return Array.from(ids)
  })

  const receiptsByShard = $derived.by(() => {
    const map = new Map<string, Receipt[]>()
    for (const r of s.receipts?.list ?? []) {
      for (const sh of new Set(r.shards)) {
        const arr = map.get(sh) ?? []
        arr.push(r)
        map.set(sh, arr)
      }
    }
    return map
  })

  const totalEntries = $derived(Math.max(s.memory?.records ?? 0, (s.feed ?? []).length))
  const anchoredEntries = $derived(s.memory?.anchored ?? 0)
  const queuedEntries = $derived(Math.max(0, s.memory?.unproven ?? totalEntries - anchoredEntries))
  const receiptCount = $derived((s.receipts?.list ?? []).length)

  const queuedShards = $derived.by(() => {
    const out = new Set<string>()
    for (const f of s.feed ?? []) {
      if (!f.anchorTxid && !f.settled) out.add(f.shard)
    }
    return Array.from(out)
  })

  const filteredTrail = $derived.by(() => {
    const q = filterText.trim().toLowerCase()
    return (s.feed ?? []).filter((f) => {
      if (selectedMemory && f.shard !== selectedMemory) return false
      if (!q) return true
      return `${f.shard} #${f.seq} ${f.text} ${f.anchorTxid ?? ''} ${f.commitHash ?? ''}`.toLowerCase().includes(q)
    })
  })

  const filteredReceipts = $derived.by(() => {
    const q = filterText.trim().toLowerCase()
    return (s.receipts?.list ?? []).filter((r) => {
      if (selectedMemory && !r.shards.includes(selectedMemory)) return false
      if (!q) return true
      return `${r.answer ?? ''} ${r.shards.join(' ')} ${r.token ?? ''}`.toLowerCase().includes(q)
    })
  })

  const selectedNotebook = $derived(selectedMemory ? notebooks.find((n) => n.id === selectedMemory) ?? null : null)
  const watchedRepos = $derived(s.watchedRepos ?? [])
  const capEntries = $derived(capResult?.tree?.entries ?? [])
  const capActiveBlob = $derived(capSelectedEntry && capResult?.blobs ? capResult.blobs[capSelectedEntry.blobHash] : null)

  function anchorLabel(f: FeedFragment): { text: string; tone: 'ok' | 'amber' | 'mut' } {
    if (f.settled && (f.blockHeight ?? 0) > 0) {
      return { text: `Anchor #${f.batchN} · Block ${f.blockHeight}`, tone: 'ok' }
    }
    if (f.settled) {
      return { text: `Anchor #${f.batchN} · Confirmed`, tone: 'ok' }
    }
    if (f.anchorTxid) {
      return { text: `Anchor #${f.batchN} · Broadcast`, tone: 'amber' }
    }
    return { text: 'Queued for 20s anchor', tone: 'mut' }
  }

  async function runSave(e?: Event) {
    e?.preventDefault()
    const text = saveText.trim()
    const rawTarget = saveMemory === '__custom__' ? customMemory : saveMemory
    const mem = rawTarget.trim().toLowerCase().replace(/[^a-z0-9._/-]+/g, '-') || 'default'
    if (!text || saveBusy) return
    saveBusy = true
    saveErr = ''
    try {
      const r = await postJSON('/v1/tools/remember', {
        shard: mem,
        text,
        autoAnchor: false
      })
      if (!r.ok) {
        saveErr = r.data.error ?? `Could not remember entry (${r.status})`
        return
      }
      saveText = ''
      if (saveMemory === '__custom__') {
        saveMemory = mem
        customMemory = ''
      }
      listTab = 'trail'
      onToast(`Remembered in ${prettyMemoryName(mem)} · queued for BSV anchor`)
      await onRefresh()
    } finally {
      saveBusy = false
    }
  }

  async function runAnchorQueued() {
    if (anchoring) return
    const targets = selectedMemory ? [selectedMemory] : queuedShards.length > 0 ? queuedShards : ['default']
    anchoring = true
    try {
      let anchoredCount = 0
      for (const sh of targets.slice(0, 4)) {
        const r = await operatorJSON('POST', '/v1/tools/anchor', { shard: sh }, `Anchor ${sh} on BSV`)
        if (!r) return
        if (!r.ok) {
          onToast(r.data.error ?? `Anchor failed for ${sh}`, true)
          return
        }
        anchoredCount += 1
      }
      if (anchoredCount > 0) {
        onToast(`Anchored ${anchoredCount} ${anchoredCount === 1 ? 'memory' : 'memories'} on BSV`)
        await onRefresh()
      }
    } finally {
      anchoring = false
    }
  }

  async function runProveEntry(f: FeedFragment) {
    const key = `${f.shard}#${f.seq}`
    if (provingKey) return
    provingKey = key
    verifyErr = ''
    try {
      let res = await proveReceiptBundle({ memory: f.shard, seq: f.seq })
      if (!res.ok && res.error && res.error.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ memory: f.shard, seq: f.seq, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not prove memory entry', true)
        return
      }
      downloadReceiptBundle(res.bundle, `${f.shard}-${f.seq}`)
      onToast(`Downloaded ${f.shard}-${f.seq}.receipt.json`)
      verifyOpen = true
      await runVerifyBundleObject(res.bundle)
      await onRefresh()
    } finally {
      provingKey = ''
    }
  }

  async function runDownloadReceiptBundle(r: Receipt) {
    const tok = r.token?.trim()
    if (!tok || provingKey) return
    provingKey = tok
    try {
      let res = await proveReceiptBundle({ token: tok })
      if (!res.ok && res.error && res.error.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ token: tok, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not export .receipt.json', true)
        return
      }
      downloadReceiptBundle(res.bundle, `receipt-${shortSha(tok.replace(/^nektar[rx]1\./, ''))}`)
      onToast('Downloaded standalone .receipt.json')
    } finally {
      provingKey = ''
    }
  }

  async function runAsk(e?: Event) {
    e?.preventDefault()
    const q = askInput.trim()
    if (!q || askBusy) return
    askBusy = true
    askErr = ''
    try {
      const recPayload: Record<string, unknown> = { query: q, limit: 4 }
      if (askScope) recPayload.shard = askScope
      const rec = await postJSON<{
        items?: Array<{ shard: string; seq: number; text?: string }>
        results?: Array<{ shard: string; seq: number; text?: string }>
      }>('/v1/tools/recall', recPayload)
      if (!rec.ok) {
        askErr = rec.data.error ?? `Recall failed (${rec.status})`
        return
      }
      const hits = (rec.data.items ?? rec.data.results ?? []).filter((h) => h && h.text)
      if (!hits.length) {
        askErr = 'No matching facts found in your Memories.'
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
        askErr = ga.data.error ?? 'Answer could not be cryptographically grounded.'
        return
      }
      askInput = ''
      verifyOpen = true
      await runVerifyToken(ga.data.receiptToken, ga.data.verifyUrl ?? '')
      await onRefresh()
    } finally {
      askBusy = false
    }
  }

  async function runVerifyForm(e?: Event) {
    e?.preventDefault()
    const raw = verifyInput.trim().replace(/^#/, '')
    if (!raw || verifyBusy) return
    if (raw.startsWith('{')) {
      try {
        await runVerifyBundleObject(JSON.parse(raw) as Record<string, unknown>)
      } catch {
        verifyErr = 'Invalid JSON bundle. Paste a nektarr1.* token or pick a .receipt.json file.'
      }
      return
    }
    await runVerifyToken(raw)
  }

  async function runVerifyToken(rawToken: string, knownUrl = '') {
    const tok = rawToken.trim().replace(/^#/, '')
    if (!tok) return
    verifyBusy = true
    verifyErr = ''
    try {
      const r = await fetch('/v1/verify', {
        method: 'POST',
        headers: { 'content-type': 'application/json', accept: 'application/json' },
        body: JSON.stringify({ token: tok })
      })
      const data = (await r.json().catch(() => ({}))) as VerifyReceiptPayload & { error?: string }
      if (!r.ok && data.error) {
        verifyErr = data.error
        return
      }
      verifyResult = { data, token: tok, url: knownUrl || data.receipt?.verifyUrl || `/verify#${encodeURIComponent(tok)}` }
    } catch (e) {
      verifyErr = String(e)
    } finally {
      verifyBusy = false
    }
  }

  async function runVerifyBundleFile(file: File) {
    verifyBusy = true
    verifyErr = ''
    try {
      const rawText = await file.text()
      await runVerifyBundleRaw(rawText)
    } catch (e) {
      verifyErr = String(e)
    } finally {
      verifyBusy = false
    }
  }

  async function runVerifyBundleObject(bundle: Record<string, unknown>) {
    verifyBusy = true
    verifyErr = ''
    try {
      await runVerifyBundleRaw(JSON.stringify(bundle))
    } catch (e) {
      verifyErr = String(e)
    } finally {
      verifyBusy = false
    }
  }

  async function runVerifyBundleRaw(rawText: string) {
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
      verifyErr = j.error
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
  }

  async function sha256Hex(buf: ArrayBuffer): Promise<string> {
    if (!crypto?.subtle) return ''
    const dig = await crypto.subtle.digest('SHA-256', buf)
    return Array.from(new Uint8Array(dig))
      .map((b) => b.toString(16).padStart(2, '0'))
      .join('')
  }

  async function runIngest(dryRun: boolean) {
    importBusy = true
    importErr = ''
    try {
      const payload: Record<string, unknown> = {
        dryRun,
        scrubPrivate,
        autoAnchor: false
      }
      if (targetRepo.trim()) payload.repo = targetRepo.trim()

      if (importTab === 'files') {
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
        onToast(`Imported ${res.data.createdFragments} entries into ${repo}`)
        importOpen = false
        pickedFiles = []
        importPreview = null
        await onRefresh()
        if (repo) onOpenRepo(repo, undefined, 'lineage')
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
        unwatch ? 'Unwatch Git repository' : 'Index and watch Git repository'
      )
      if (!res) return
      if (!res.ok) {
        importErr = res.data.error ?? `Workspace action failed (${res.status})`
        return
      }
      onToast(unwatch ? `Unwatched ${dir}` : `Watching ${res.data.stats?.shard ?? dir}`)
      await onRefresh()
      if (!unwatch && res.data.stats?.shard) {
        importOpen = false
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
      importOpen = false
      capFile = null
      capResult = null
      await onRefresh()
      onOpenRepo(clean, undefined, 'lineage')
    } finally {
      capBusy = false
    }
  }

  async function copyText(val: string, label: string) {
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast(`${label} copied`)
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
      importOpen = true
      importTab = 'capsule'
      void inspectCapsule(f)
    }
  }}
/>

<input
  bind:this={receiptPickerEl}
  type="file"
  accept=".json,application/json"
  class="hidden"
  onchange={(e) => {
    const inp = e.currentTarget as HTMLInputElement
    const f = inp.files?.[0] ?? null
    inp.value = ''
    if (f) {
      verifyOpen = true
      void runVerifyBundleFile(f)
    }
  }}
/>

<div class="page">
  <header class="head">
    <div>
      <h1>Memories</h1>
      <p class="sub">Signed local knowledge anchored on BSV in 20s batches, provable with standalone .receipt.json bundles.</p>
    </div>
    <div class="head-acts">
      <button
        type="button"
        class="btn-sec"
        class:on={importOpen}
        onclick={() => {
          importOpen = !importOpen
          if (importOpen) verifyOpen = false
        }}
      >
        {importOpen ? 'Close import' : 'Import…'}
      </button>
      <button
        type="button"
        class="btn-sec"
        class:on={verifyOpen}
        onclick={() => {
          verifyOpen = !verifyOpen
          if (verifyOpen) importOpen = false
        }}
      >
        {verifyOpen ? 'Close verify' : 'Verify receipt'}
      </button>
    </div>
  </header>

  <!-- Core Product Loop: Remember -> Anchor -> Prove -> Verify -->
  <section class="loop-bar" aria-label="Provable memory loop">
    <button
      type="button"
      class="stage"
      onclick={() => {
        listTab = 'trail'
        rememberInputEl?.focus()
      }}
    >
      <span class="st-top">
        <span class="st-num num">1</span>
        <strong>Remember</strong>
      </span>
      <span class="st-val num">{totalEntries} {totalEntries === 1 ? 'entry' : 'entries'} · {notebooks.length} {notebooks.length === 1 ? 'memory' : 'memories'}</span>
    </button>

    <span class="st-arrow" aria-hidden="true">→</span>

    <div class="stage">
      <span class="st-top">
        <span class="st-num num">2</span>
        <strong>Anchor</strong>
        {#if queuedEntries > 0}
          <button type="button" class="stage-act" disabled={anchoring} onclick={() => void runAnchorQueued()}>
            {anchoring ? 'Anchoring…' : 'Anchor now'}
          </button>
        {/if}
      </span>
      <span class="st-val num">
        <span class:ok={anchoredEntries > 0}>{anchoredEntries} anchored</span>
        {#if queuedEntries > 0}
          · <span class="amber">{queuedEntries} queued</span>
        {:else}
          · 20s batch
        {/if}
      </span>
    </div>

    <span class="st-arrow" aria-hidden="true">→</span>

    <button type="button" class="stage" class:active={listTab === 'receipts'} onclick={() => (listTab = 'receipts')}>
      <span class="st-top">
        <span class="st-num num">3</span>
        <strong>Prove</strong>
      </span>
      <span class="st-val num">
        <span class:amber={receiptCount > 0}>{receiptCount} {receiptCount === 1 ? 'receipt' : 'receipts'}</span> · .receipt.json
      </span>
    </button>

    <span class="st-arrow" aria-hidden="true">→</span>

    <button
      type="button"
      class="stage"
      class:active={verifyOpen}
      onclick={() => {
        verifyOpen = !verifyOpen
        if (verifyOpen) importOpen = false
      }}
    >
      <span class="st-top">
        <span class="st-num num">4</span>
        <strong>Verify</strong>
      </span>
      <span class="st-val">Drop file or paste token</span>
    </button>
  </section>

  <!-- Always-Ready Step 1: Inline Remember Bar -->
  <form class="remember-bar" onsubmit={runSave} aria-label="Remember a fact">
    <input
      bind:this={rememberInputEl}
      type="text"
      class="main-in"
      bind:value={saveText}
      placeholder="Remember a fact, customer decision, or policy (encrypted by default)…"
      disabled={saveBusy}
    />
    <select class="mem-sel" bind:value={saveMemory} aria-label="Target memory" disabled={saveBusy}>
      {#each memoryChoices as id}
        <option value={id}>{prettyMemoryName(id)}</option>
      {/each}
      <option value="__custom__">+ New memory…</option>
    </select>
    {#if saveMemory === '__custom__'}
      <input
        type="text"
        class="new-mem-in"
        bind:value={customMemory}
        placeholder="memory-name"
        aria-label="New memory name"
        disabled={saveBusy}
      />
    {/if}
    <button type="submit" class="btn-pri" disabled={saveBusy || !saveText.trim()}>
      {saveBusy ? 'Saving…' : 'Remember'}
    </button>
  </form>
  {#if saveErr}<p class="bar-err">{saveErr}</p>{/if}

  <!-- Collapsible Step 4: Unified Verify Tray -->
  {#if verifyOpen}
    <section class="tray" aria-label="Verify receipt or AuditBundle">
      <div class="tray-head">
        <h2>Verify proof offline</h2>
        <button type="button" class="text-btn" onclick={() => (verifyOpen = false)}>Close</button>
      </div>
      <form class="ask-form" onsubmit={runVerifyForm}>
        <input
          type="text"
          class="main-in mono"
          bind:value={verifyInput}
          placeholder="Paste nektarr1.* or nektarx1.* token, or pick/drop a .receipt.json bundle…"
          disabled={verifyBusy}
        />
        <button type="button" class="btn-sec" disabled={verifyBusy} onclick={() => receiptPickerEl?.click()}>
          Pick .receipt.json
        </button>
        <button type="submit" class="btn-pri" disabled={verifyBusy || !verifyInput.trim()}>
          {verifyBusy ? 'Checking…' : 'Verify'}
        </button>
      </form>
      {#if verifyErr}<p class="bar-err">{verifyErr}</p>{/if}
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
  {/if}

  <!-- Collapsible Secondary Import Panel (Files | URL / Folder | Watch Git | .nkt) -->
  {#if importOpen}
    <section class="tray" aria-label="Import files, URLs, Git repos, or Capsules">
      <div class="tray-head">
        <div class="seg" role="tablist">
          <button type="button" role="tab" aria-selected={importTab === 'files'} class:on={importTab === 'files'} onclick={() => { importTab = 'files'; importPreview = null }}>
            Files {pickedFiles.length > 0 ? `(${pickedFiles.length})` : ''}
          </button>
          <button type="button" role="tab" aria-selected={importTab === 'source'} class:on={importTab === 'source'} onclick={() => { importTab = 'source'; importPreview = null }}>
            URL / Folder
          </button>
          <button type="button" role="tab" aria-selected={importTab === 'watch'} class:on={importTab === 'watch'} onclick={() => { importTab = 'watch'; importPreview = null }}>
            Watch Git {watchedRepos.length > 0 ? `(${watchedRepos.length})` : ''}
          </button>
          <button
            type="button"
            role="tab"
            aria-selected={importTab === 'capsule'}
            class:on={importTab === 'capsule'}
            onclick={() => {
              importTab = 'capsule'
              if (!capFile) capsulePickerEl?.click()
            }}
          >
            Inspect .nkt
          </button>
        </div>
        <button type="button" class="text-btn" onclick={() => (importOpen = false)}>Close</button>
      </div>

      {#if importTab === 'files' || importTab === 'source'}
        {#if importTab === 'files'}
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
              <strong>Choose or drop Markdown, JSON, notes, or code files</strong>
              <span>Structural ~400-word chunking with fail-closed secret scrubbing</span>
            {:else}
              <strong>{pickedFiles.length} {pickedFiles.length === 1 ? 'file' : 'files'} ready</strong>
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

        <div class="tray-foot">
          <div class="opts">
            <input type="text" class="sm-in" bind:value={targetRepo} placeholder="Target memory (optional)" />
            <label class="chk">
              <input type="checkbox" bind:checked={scrubPrivate} />
              <span>Scrub PII and block secrets</span>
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
            <span><strong>{importPreview.scannedFiles}</strong> files · <strong>{Math.max(1, Math.round(importPreview.totalBytes / 1024))} KB</strong> · <strong>{importPreview.createdFragments || importPreview.previews?.reduce((a, p) => a + (p.estimatedChunks || 1), 0) || 0}</strong> entries</span>
            {#if importPreview.redactedPii}<span class="amber">{importPreview.redactedPii} PII redacted</span>{/if}
            {#if importPreview.blockedFiles?.length}
              <span class="bad">Blocked {importPreview.blockedFiles.length} secret-bearing file(s)</span>
            {/if}
          </div>
        {/if}
        {#if importErr}<p class="bar-err">{importErr}</p>{/if}
      {:else if importTab === 'watch'}
        <div class="ask-form">
          <input type="text" class="main-in" bind:value={watchDir} placeholder=". or /path/to/git-repo" />
          <button type="button" class="btn-pri" disabled={importBusy} onclick={() => void runWatch(watchDir, false)}>
            {importBusy ? 'Indexing…' : 'Index and watch'}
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
                <button type="button" class="text-btn" disabled={importBusy} onclick={() => void runWatch(wr.rootPath, true)}>Unwatch</button>
              </div>
            {/each}
          </div>
        {/if}
        {#if importErr}<p class="bar-err">{importErr}</p>{/if}
      {:else}
        {#if !capFile}
          <button type="button" class="drop-box" onclick={() => capsulePickerEl?.click()}>
            <strong>Choose or drop a .nkt Capsule file</strong>
            <span>Offline SPV and signature verification before importing into a Memory</span>
          </button>
        {:else}
          <div class="tray-head">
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
            <button type="button" class="text-btn" onclick={() => capsulePickerEl?.click()}>Pick another</button>
          </div>
          {#if capLoading}
            <p class="mut sm-txt">Verifying Capsule signatures and Merkle proofs offline…</p>
          {:else if capErr}
            <p class="bar-err">{capErr}</p>
          {:else if capResult}
            {#if capSelectedEntry}
              <button type="button" class="text-btn" onclick={() => (capSelectedEntry = null)}>← Back to {capEntries.length} files</button>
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
              <div class="tray-foot">
                <input type="text" class="sm-in" bind:value={capTarget} placeholder="Target memory name" />
                <div class="head-acts">
                  <button type="button" class="btn-sec" disabled={capBusy} onclick={() => void importCapsule(false)}>Import as copy</button>
                  <button type="button" class="btn-pri" disabled={capBusy} onclick={() => void importCapsule(true)}>
                    {capBusy ? 'Importing…' : 'Import and merge'}
                  </button>
                </div>
              </div>
            {/if}
          {/if}
        {/if}
      {/if}
    </section>
  {/if}

  <!-- Single Connected Workspace: 2 Tabs (Audit Trail | Receipts) -->
  <section class="list-sec">
    <div class="list-head">
      <div class="tabs" role="tablist">
        <button type="button" role="tab" aria-selected={listTab === 'trail'} class:on={listTab === 'trail'} onclick={() => (listTab = 'trail')}>
          Audit trail <span class="cnt num">{filteredTrail.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={listTab === 'receipts'} class:on={listTab === 'receipts'} onclick={() => (listTab = 'receipts')}>
          Receipts <span class="cnt num">{filteredReceipts.length}</span>
        </button>
      </div>
      <input
        type="search"
        class="filter-in"
        bind:value={filterText}
        placeholder={listTab === 'trail' ? 'Filter entries, commits, or txids…' : 'Filter receipts…'}
      />
    </div>

    <!-- Single Memory Scope Strip (replaces separate Memories tab) -->
    {#if notebooks.length > 0}
      <div class="mem-strip">
        <div class="mem-filter" role="tablist" aria-label="Filter by memory">
          <button type="button" role="tab" aria-selected={selectedMemory === ''} class:on={selectedMemory === ''} onclick={() => (selectedMemory = '')}>
            All memories <span class="num mut">{totalEntries}</span>
          </button>
          {#each notebooks as nb (nb.id)}
            <button
              type="button"
              role="tab"
              aria-selected={selectedMemory === nb.id}
              class:on={selectedMemory === nb.id}
              onclick={() => (selectedMemory = selectedMemory === nb.id ? '' : nb.id)}
            >
              {nb.name} <span class="num mut">{nb.count}</span>
            </button>
          {/each}
        </div>
        {#if selectedNotebook}
          <div class="mem-strip-acts">
            <button type="button" class="text-btn accent" onclick={() => onOpenRepo(selectedNotebook.id, undefined, 'lineage')}>
              Lineage &amp; files →
            </button>
            {#if marketEnabled}
              <button type="button" class="text-btn" onclick={() => onSellMemory(selectedNotebook.id)}>
                {selectedNotebook.priceSats ? `Listed (${fmtSats(selectedNotebook.priceSats)} sats)` : 'Sell'}
              </button>
            {/if}
          </div>
        {/if}
      </div>
    {/if}

    {#if listTab === 'trail'}
      {#if filteredTrail.length === 0}
        <div class="empty">
          <p>{filterText || selectedMemory ? 'No matching entries in this view.' : 'No memories recorded yet.'}</p>
          <span>Type a fact in the Remember bar above, or click Import to ingest Markdown, Git repositories, or .nkt Capsules.</span>
        </div>
      {:else}
        <div class="rows">
          {#each filteredTrail as f (`${f.shard}#${f.seq}`)}
            {@const anc = anchorLabel(f)}
            {@const shardReceipts = receiptsByShard.get(f.shard) ?? []}
            {@const proveKey = `${f.shard}#${f.seq}`}
            <article class="trail-row">
              <div class="trail-main">
                <div class="trail-top">
                  <button
                    type="button"
                    class="mem-ref"
                    onclick={() => onOpenRepo(f.shard, undefined, 'lineage')}
                    title="Open Memory lineage and Git files"
                  >
                    {prettyMemoryName(f.shard)}<span class="mut mono">#{f.seq}</span>
                  </button>
                  <span class="sep">·</span>
                  <span class="anc-state" class:ok={anc.tone === 'ok'} class:amber={anc.tone === 'amber'} class:mut={anc.tone === 'mut'}>
                    {anc.text}
                  </span>
                  {#if f.encrypted}
                    <span class="sep">·</span>
                    <span class="mut sm-txt">Encrypted</span>
                  {/if}
                  {#if f.createdAt}
                    <span class="sep">·</span>
                    <span class="mut sm-txt">{agoUnix(f.createdAt)}</span>
                  {/if}
                </div>

                <button type="button" class="trail-body" onclick={() => onInspectMemory(f)}>
                  {firstLine(f.text, 240)}
                </button>

                <div class="trail-meta">
                  {#if f.commitHash}
                    <span class="mono mut">commit {shortSha(f.commitHash)}</span>
                  {/if}
                  {#if f.anchorTxid}
                    <button type="button" class="meta-link mono" onclick={() => void copyText(f.anchorTxid!, 'Anchor txid')} title="Copy full BSV anchor transaction ID">
                      tx {shortHash(f.anchorTxid, 10, 6)}
                    </button>
                  {/if}
                  {#if shardReceipts.length > 0}
                    <button
                      type="button"
                      class="meta-link amber"
                      onclick={() => onOpenRepo(f.shard, undefined, 'lineage')}
                    >
                      {shardReceipts.length} {shardReceipts.length === 1 ? 'receipt' : 'receipts'} →
                    </button>
                  {/if}
                </div>
              </div>

              <div class="trail-acts">
                <button
                  type="button"
                  class="btn-sec sm"
                  disabled={provingKey !== ''}
                  onclick={() => void runProveEntry(f)}
                  title="Anchor if needed and export a standalone .receipt.json proof"
                >
                  {provingKey === proveKey ? 'Proving…' : 'Prove'}
                </button>
              </div>
            </article>
          {/each}
        </div>
      {/if}
    {:else}
      <!-- Grounded Answer Generator right inside Receipts -->
      <form class="ask-inline" onsubmit={runAsk}>
        <input
          type="text"
          class="main-in"
          bind:value={askInput}
          placeholder="Ask a question across Memories to mint a grounded nektarr1.* receipt…"
          disabled={askBusy}
        />
        {#if notebooks.length > 0}
          <select class="mem-sel" bind:value={askScope} aria-label="Scope question to memory" disabled={askBusy}>
            <option value="">All memories</option>
            {#each notebooks as nb}
              <option value={nb.id}>{nb.name}</option>
            {/each}
          </select>
        {/if}
        <button type="submit" class="btn-pri" disabled={askBusy || !askInput.trim()}>
          {askBusy ? 'Grounding…' : 'Ask & prove'}
        </button>
      </form>
      {#if askErr}<p class="bar-err">{askErr}</p>{/if}

      {#if filteredReceipts.length === 0}
        <div class="empty">
          <p>No Receipts issued yet.</p>
          <span>Click Prove on any Audit trail entry, ask a grounded question above, or let a connected MCP agent cite a Memory.</span>
        </div>
      {:else}
        <div class="rows">
          {#each filteredReceipts as r (r.url || `${r.seq}-${r.at}`)}
            {@const isBoxRcp = (r.token ?? '').startsWith('nektarx1.')}
            <article class="trail-row">
              <div class="trail-main">
                <div class="trail-top">
                  <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:amber={r.verdict === 'amber' && !r.anchored} class:bad={r.verdict === 'red'}></span>
                  <span class="sm-txt" class:ok={r.verdict === 'green' || r.anchored} class:amber={r.verdict === 'amber' && !r.anchored} class:bad={r.verdict === 'red'}>
                    {isBoxRcp ? 'Box receipt' : r.anchored ? 'Anchored receipt' : 'Signed receipt'}
                  </span>
                  {#if r.sats && r.sats > 0}
                    <span class="sep">·</span>
                    <span class="ok num sm-txt">+{fmtSats(r.sats)} sats</span>
                  {/if}
                  {#if r.at}
                    <span class="sep">·</span>
                    <span class="mut sm-txt">{agoUnix(Math.floor(r.at / 1000))}</span>
                  {/if}
                </div>

                <button type="button" class="trail-body" onclick={() => onInspectReceipt(r)}>
                  {firstLine(r.answer || `Verified answer (${r.shards.map(prettyMemoryName).join(', ')})`, 160)}
                </button>

                <div class="trail-meta">
                  {#if r.token}
                    <span class="mono mut">{shortHash(r.token, 18, 8)}</span>
                  {/if}
                  {#each r.shards as sh}
                    <button type="button" class="meta-link" onclick={() => onOpenRepo(sh, undefined, 'lineage')}>
                      {prettyMemoryName(sh)} →
                    </button>
                  {/each}
                </div>
              </div>

              <div class="trail-acts">
                {#if r.token && !isBoxRcp}
                  <button
                    type="button"
                    class="btn-sec sm"
                    disabled={provingKey !== ''}
                    onclick={() => void runDownloadReceiptBundle(r)}
                    title="Export standalone .receipt.json bundle"
                  >
                    {provingKey === r.token ? 'Exporting…' : '.receipt.json'}
                  </button>
                {/if}
              </div>
            </article>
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
    max-width: 960px;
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
  h2 {
    margin: 0;
    font-size: var(--text-body);
    font-weight: 600;
    color: var(--ink);
  }
  .sub {
    margin: 0.2rem 0 0;
    color: var(--mut);
    max-width: 62ch;
    font-size: var(--text-sm);
  }
  .head-acts {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }

  /* 4-Stage Interactive Loop Strip */
  .loop-bar {
    display: grid;
    grid-template-columns: 1fr auto 1fr auto 1fr auto 1fr;
    align-items: center;
    gap: 0.35rem;
    padding: 0.7rem 0.9rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
  }
  .stage {
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
    padding: 0.35rem 0.45rem;
    border-radius: 8px;
    border: 1px solid transparent;
    background: none;
    color: var(--ink);
    text-align: left;
    min-width: 0;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  button.stage {
    cursor: pointer;
  }
  button.stage:hover {
    background: var(--surf2);
  }
  button.stage.active {
    background: var(--amber-soft);
    border-color: var(--amber-line);
  }
  .st-top {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    font-size: var(--text-sm);
    font-weight: 600;
  }
  .st-num {
    width: 18px;
    height: 18px;
    border-radius: 50%;
    border: 1px solid var(--line2);
    color: var(--mut);
    display: grid;
    place-items: center;
    font-size: 11px;
    font-weight: 600;
    flex-shrink: 0;
  }
  .st-val {
    font-size: var(--text-sm);
    color: var(--mut);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .st-arrow {
    color: var(--mut2);
    font-size: var(--text-sm);
    user-select: none;
  }
  .stage-act {
    margin-left: auto;
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    transition: color 140ms var(--ease);
  }
  .stage-act:hover:not(:disabled) { color: var(--amber-hi); }
  .stage-act:disabled { opacity: 0.5; cursor: default; }

  /* Always-ready inline Remember bar */
  .remember-bar,
  .ask-form,
  .ask-inline {
    display: flex;
    gap: 0.45rem;
    align-items: center;
    flex-wrap: wrap;
  }
  .main-in {
    flex: 1;
    min-width: 220px;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: var(--radius);
    color: var(--ink);
    padding: 0.62rem 0.85rem;
    font-size: var(--text-body);
    transition: border-color 140ms var(--ease);
  }
  .main-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .mem-sel,
  .new-mem-in,
  .sm-in {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: var(--radius);
    color: var(--ink);
    padding: 0.6rem 0.72rem;
    font-size: var(--text-sm);
  }
  .new-mem-in { width: 135px; }
  .sm-in { padding: 0.44rem 0.65rem; min-width: 170px; }
  .bar-err {
    margin: -0.45rem 0 0;
    color: var(--bad);
    font-size: var(--text-sm);
  }

  /* Collapsible Tray (Verify / Import) */
  .tray {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    padding: 0.95rem 1.05rem;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .tray-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .tray-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .seg {
    display: inline-flex;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 9px;
    padding: 2px;
    gap: 2px;
    flex-wrap: wrap;
  }
  .seg button {
    background: none;
    border: 0;
    color: var(--mut);
    padding: 0.34rem 0.68rem;
    border-radius: 7px;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .seg button:hover { color: var(--ink); }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }

  .drop-box {
    width: 100%;
    padding: 1.1rem;
    border: 1.5px dashed var(--line2);
    border-radius: var(--radius);
    background: var(--bg);
    color: var(--ink);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.25rem;
    cursor: pointer;
    transition: border-color 140ms var(--ease);
  }
  .drop-box:hover { border-color: var(--amber); }
  .drop-box strong { font-size: var(--text-body); }
  .drop-box span { font-size: var(--text-sm); color: var(--mut); }
  .opts {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .chk {
    display: inline-flex;
    align-items: center;
    gap: 0.38rem;
    font-size: var(--text-sm);
    color: var(--ink2);
    cursor: pointer;
  }
  .chk input { accent-color: var(--amber); margin: 0; }
  .prev-box {
    display: flex;
    gap: 0.85rem;
    flex-wrap: wrap;
    padding: 0.55rem 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
  }
  .wlist, .cap-files {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
  }
  .witem, .cap-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.5rem 0.2rem;
    border-bottom: 1px solid var(--line);
    background: none;
    border-left: 0;
    border-right: 0;
    border-top: 0;
    color: var(--ink);
    text-align: left;
    font-size: var(--text-sm);
  }
  .cap-row { cursor: pointer; }
  .cap-row:hover { color: var(--amber); }
  .wjump {
    background: none;
    border: 0;
    padding: 0;
    color: var(--ink);
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.1rem;
    cursor: pointer;
  }
  .cap-pre {
    margin: 0;
    padding: 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
    color: var(--ink2);
    max-height: 260px;
    overflow: auto;
    white-space: pre-wrap;
  }

  /* Connected History List */
  .list-sec {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .list-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    border-bottom: 1px solid var(--line);
  }
  .tabs {
    display: flex;
    gap: 1.25rem;
  }
  .tabs button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 0.45rem 0 0.6rem;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    transition: color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .tabs button:hover { color: var(--ink); }
  .tabs button.on {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }
  .cnt {
    font-size: var(--text-sm);
    color: var(--mut2);
  }
  .filter-in {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.36rem 0.65rem;
    font-size: var(--text-sm);
    width: 240px;
    margin-bottom: 0.4rem;
  }
  .filter-in:focus {
    outline: none;
    border-color: var(--line2);
  }

  /* Memory Filter Strip */
  .mem-strip {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .mem-filter {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    flex-wrap: wrap;
  }
  .mem-filter button {
    background: none;
    border: 1px solid transparent;
    border-radius: 8px;
    padding: 0.28rem 0.6rem;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .mem-filter button:hover {
    color: var(--ink);
    background: var(--surf);
  }
  .mem-filter button.on {
    color: var(--ink);
    font-weight: 600;
    background: var(--surf);
    border-color: var(--line2);
  }
  .mem-strip-acts {
    display: flex;
    align-items: center;
    gap: 0.85rem;
  }

  /* Audit Trail & Receipts Rows (1px hairlines, zero nested cards) */
  .rows {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
  }
  .trail-row {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
    padding: 0.85rem 0.25rem;
    border-bottom: 1px solid var(--line);
  }
  .trail-main {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
    min-width: 0;
    flex: 1;
  }
  .trail-top {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex-wrap: wrap;
    font-size: var(--text-sm);
  }
  .mem-ref {
    background: none;
    border: 0;
    padding: 0;
    color: var(--ink);
    font-weight: 600;
    font-size: var(--text-sm);
    cursor: pointer;
    transition: color 140ms var(--ease);
  }
  .mem-ref:hover { color: var(--amber); }
  .sep { color: var(--mut2); }
  .anc-state { font-size: var(--text-sm); font-weight: 500; }
  .trail-body {
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    color: var(--ink);
    font-size: var(--text-body);
    line-height: 1.5;
    cursor: pointer;
    word-break: break-word;
    transition: color 140ms var(--ease);
  }
  .trail-body:hover { color: var(--amber-hi); }
  .trail-meta {
    display: flex;
    align-items: center;
    gap: 0.85rem;
    flex-wrap: wrap;
    font-size: var(--text-sm);
  }
  .meta-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    transition: color 140ms var(--ease);
  }
  .meta-link:hover { color: var(--ink); }
  .meta-link.amber { color: var(--amber); }
  .trail-acts {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex-shrink: 0;
    padding-top: 0.15rem;
  }
  .rdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut);
    flex-shrink: 0;
  }
  .rdot.ok { background: var(--ok); }
  .rdot.amber { background: var(--amber); }
  .rdot.bad { background: var(--bad); }

  .empty {
    padding: 2rem 1rem;
    text-align: center;
    border: 1px dashed var(--line);
    border-radius: var(--radius-lg);
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }
  .empty p { margin: 0; font-weight: 600; color: var(--ink); }
  .empty span { color: var(--mut); font-size: var(--text-sm); }

  /* Shared Buttons */
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: var(--radius);
    padding: 0.56rem 1rem;
    font-size: var(--text-sm);
    font-weight: 700;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease);
  }
  .btn-pri:hover:not(:disabled) { background: var(--amber-hi); }
  .btn-pri:disabled { opacity: 0.45; cursor: default; }

  .btn-sec {
    background: var(--surf);
    color: var(--ink);
    border: 1px solid var(--line2);
    border-radius: var(--radius);
    padding: 0.54rem 0.85rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .btn-sec:hover:not(:disabled) { background: var(--surf2); }
  .btn-sec.on { border-color: var(--amber-line); background: var(--amber-soft); color: var(--amber); }
  .btn-sec.sm { padding: 0.34rem 0.68rem; border-radius: 8px; }
  .btn-sec:disabled { opacity: 0.45; cursor: default; }

  .text-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    transition: color 140ms var(--ease);
  }
  .text-btn:hover { color: var(--ink); }
  .text-btn.accent { color: var(--amber); }

  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
  .mut { color: var(--mut); }
  .sm-txt { font-size: var(--text-sm); }

  @media (max-width: 780px) {
    .page { padding: 1.1rem 1rem 2.5rem; }
    .loop-bar {
      grid-template-columns: 1fr 1fr;
      gap: 0.4rem;
    }
    .st-arrow { display: none; }
    .filter-in { width: 100%; }
    .trail-row { flex-direction: column; gap: 0.55rem; }
    .trail-acts { width: 100%; justify-content: flex-end; }
  }
</style>
