<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    BoxCatalogItem,
    DockClient,
    FeedFragment,
    MemoryDeepLink,
    MemoryDeepLinkAction,
    MemoryModality,
    PlaygroundTab,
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
    describeFact,
    isInternalToolRecord
  } from '../lib/graph'
  import { downloadReceiptBundle, operatorJSON, postJSON, proveReceiptBundle } from '../lib/api'
  import { canSignWithBrc100 } from '../lib/custodyZk'
  import { agoUnix, bytesToBase64, firstLine, fmtSats, prettyMemoryName } from '../lib/format'
  import { buildLensHref, buildMemoryHref } from '../lib/router'
  import { CLEARANCE_TIERS, clearanceTierForLevel, type ClearanceTierId } from '../lib/trust'
  import { detectOntologyConflict, projectFragmentsAtBlock } from '../lib/governance'
  import { isDockLiveState } from '../lib/playground'
  import type { ResolvedTheme } from '../lib/theme'
  import ThreadPanel from './ThreadPanel.svelte'
  import ReceiptXRay from './ReceiptXRay.svelte'
  import MarketDashboard from './MarketDashboard.svelte'
  import PlaygroundView from './PlaygroundView.svelte'
  import TelemetryDashboard from './TelemetryDashboard.svelte'
  import AgentStatusStrip from './AgentStatusStrip.svelte'
  import QuickstartStoryCard from './QuickstartStoryCard.svelte'

  interface Props {
    s: State
    dockedApps: DockClient[]
    pulse: PulseSignal | null
    lens: StageLens
    playgroundTab?: PlaygroundTab
    playgroundTabSeq?: number
    playgroundMemory?: string
    memoryDeepLink?: MemoryDeepLink | null
    marketEnabled: boolean
    complianceMode?: boolean
    theme: ResolvedTheme
    notebookFilter: string
    queuedCount: number
    countdownSec: number
    initialVerifyToken: string
    incomingFiles: File[]
    incomingCapsule: File | null
    incomingReceiptFile: File | null
    onClearVerifyToken: () => void
    onClearMemoryDeepLink?: () => void
    onClearIncoming: () => void
    onNotebookFilterChange: (nb: string) => void
    onSelectLens: (l: StageLens) => void
    onNavigateUrl?: (href: string, replace?: boolean) => void
    onPlaygroundTabChange?: (tab: PlaygroundTab) => void
    onPlaygroundMemoryChange?: (shard: string) => void
    onOpenAppsSheet: () => void
    onOpenWalletSheet: () => void
    onOpenSettingsSheet: () => void
    onRefreshDock: () => Promise<void>
    onForgetFact: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    dockedApps,
    pulse,
    lens,
    playgroundTab = 'chat',
    playgroundTabSeq = 0,
    playgroundMemory = '',
    memoryDeepLink = null,
    marketEnabled,
    complianceMode = false,
    theme,
    notebookFilter,
    queuedCount,
    countdownSec,
    initialVerifyToken,
    incomingFiles,
    incomingCapsule,
    incomingReceiptFile,
    onClearVerifyToken,
    onClearMemoryDeepLink,
    onClearIncoming,
    onNotebookFilterChange,
    onSelectLens,
    onNavigateUrl,
    onPlaygroundTabChange,
    onPlaygroundMemoryChange,
    onOpenAppsSheet,
    onOpenWalletSheet,
    onOpenSettingsSheet,
    onRefreshDock,
    onForgetFact,
    onRefresh,
    onToast
  }: Props = $props()

  let selected = $state<ThreadNode>(null)
  let history = $state<ThreadNode[]>([])
  let hydratedFact = $state<FeedFragment | null>(null)
  let activeDeepLink = $state<MemoryDeepLink | null>(null)
  let hydrateReqId = 0

  function selectNode(next: ThreadNode, push = false, skipUrlSync = false) {
    if (push && selected) history = [...history, selected]
    else if (!push) history = []
    selected = next
    if (!skipUrlSync && next?.kind === 'fact') {
      if (
        activeDeepLink &&
        (activeDeepLink.shard !== next.shard || (activeDeepLink.seq && activeDeepLink.seq !== next.seq))
      ) {
        activeDeepLink = null
      }
      onNavigateUrl?.(
        buildMemoryHref({
          shard: next.shard,
          seq: next.seq,
          receipt: activeDeepLink?.receipt,
          cite: activeDeepLink?.cite,
          rev: activeDeepLink?.rev
        })
      )
    }
  }

  function goBack() {
    if (history.length === 0) return
    const prev = history[history.length - 1]
    history = history.slice(0, -1)
    selected = prev
    if (prev?.kind === 'fact') {
      onNavigateUrl?.(buildMemoryHref({ shard: prev.shard, seq: prev.seq }))
    }
  }

  const notebooks = $derived(buildNotebooks(s))
  const seals = $derived(buildSeals(s))
  const anchorMode = $derived(s.anchorPolicy?.mode ?? 'auto')
  const cadenceSec = $derived(s.anchorPolicy?.cadenceSec ?? 20)
  const ringCirc = 2 * Math.PI * 6
  const ringOffset = $derived(
    queuedCount > 0 && anchorMode === 'auto'
      ? ringCirc * (1 - Math.max(0, Math.min(cadenceSec, cadenceSec - countdownSec)) / cadenceSec)
      : 0
  )

  const listedByShard = $derived.by(() => {
    const m = new Map<string, State['market'][number]>()
    for (const l of s.market ?? []) m.set(l.shard, l)
    return m
  })

  // Memories state
  let rememberText = $state('')
  let rememberShard = $state('default')
  let newNotebookMode = $state(false)
  let newNotebookName = $state('')
  let rememberInputEl = $state<HTMLInputElement | null>(null)
  let rememberLevel = $state<number>(0)
  let rememberModality = $state<MemoryModality>('fact')
  let rememberSla = $state('')
  let rememberOptsOpen = $state(false)
  let rememberBusy = $state(false)
  let originFilter = $state<'all' | 'mine' | 'bought'>('all')
  let clearanceFilter = $state<'all' | ClearanceTierId>('all')
  let memFiltersOpen = $state(false)
  let asOfBlock = $state<number | null>(null)
  let filterOpen = $state(false)
  let searchQuery = $state('')
  let remoteFeed = $state<FeedFragment[] | null>(null)
  let feedReqId = 0
  let importOpen = $state(false)
  let importSource = $state('')
  let importBusy = $state(false)
  let fileInputEl = $state<HTMLInputElement | null>(null)

  // First-60-seconds interactive storyline card (auto-hides once complete or dismissed)
  const QS_DISMISS_KEY = 'nektar.quickstart.dismissed'
  let qsDismissed = $state<boolean>(
    typeof window !== 'undefined' && window.localStorage?.getItem(QS_DISMISS_KEY) === '1'
  )
  let qsProving = $state(false)
  function dismissQuickstart() {
    qsDismissed = true
    try {
      window.localStorage.setItem(QS_DISMISS_KEY, '1')
    } catch {}
  }

  $effect(() => {
    if (notebookFilter) {
      rememberShard = notebookFilter
      newNotebookMode = false
    }
  })

  // Anchor timing controls & BRC-100 signing gate
  let anchoring = $state(false)
  let policyBusy = $state(false)
  let proving = $state(false)
  let brc100Prompt = $state<string | null>(null)
  const brc100Gate = $derived(canSignWithBrc100(s.treasury.brc100, s.network))
  $effect(() => {
    if (brc100Gate.allowed) brc100Prompt = null
  })

  // Verify view state
  let verifyInput = $state('')
  let verifyBusy = $state(false)
  let verifyErr = $state('')
  let externalVerify = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let verifyPickerEl = $state<HTMLInputElement | null>(null)

  const verifySamples = $derived.by(() => {
    const list = s.receipts?.list ?? []
    const spv = list.find((r) => r.token && !r.zkTier)
    const g1 = list.find((r) => r.token && r.zkTier === 'gear1_plonk')
    const g2 = list.find((r) => r.token && r.zkTier === 'gear2_groth16')
    return [
      spv?.token ? { id: 'spv', label: 'Latest receipt', token: spv.token } : null,
      s.zk?.enabled && g1?.token ? { id: 'g1', label: 'Private ZK (PLONK · Exp)', token: g1.token } : null,
      s.zk?.enabled && g2?.token ? { id: 'g2', label: 'Private ZK (Groth16 · Exp)', token: g2.token } : null
    ].filter((x): x is { id: string; label: string; token: string } => Boolean(x))
  })

  // Market dashboard highlight state & WASM tools catalog
  let marketHighlightShard = $state('')
  let marketBusy = $state(false)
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

  const preCommitCheck = $derived(
    rememberText.trim().length >= 8
      ? detectOntologyConflict(rememberText, s.feed ?? [])
      : { consistent: true as const }
  )

  const historicalBlocks = $derived.by(() => {
    const heights = new Set<number>()
    for (const f of s.feed ?? []) {
      if (f.blockHeight && f.blockHeight > 0) heights.add(f.blockHeight)
      if (f.retractedAtBlock && f.retractedAtBlock > 0) heights.add(f.retractedAtBlock)
    }
    return Array.from(heights).sort((a, b) => b - a)
  })

  const allCleanFacts = $derived.by(() => {
    const rawBase = isFiltered && remoteFeed !== null ? remoteFeed : (s.feed ?? [])
    const base = asOfBlock !== null ? projectFragmentsAtBlock(rawBase, asOfBlock) : rawBase
    const q = searchQuery.trim().toLowerCase()
    const filtered = base.filter((f) => {
      if (isInternalToolRecord(f)) return false
      if (notebookFilter && f.shard !== notebookFilter) return false
      if (!q) return true
      return `${f.shard} ${f.text} ${f.purchase?.sellerHandle ?? ''} ${f.purchase?.offerTitle ?? ''}`.toLowerCase().includes(q)
    })
    return deduplicateFacts(filtered)
  })

  const originCounts = $derived.by(() => {
    let bought = 0
    let mine = 0
    for (const grp of allCleanFacts) {
      if (grp.fact.origin === 'bought') bought += 1
      else mine += 1
    }
    return { all: allCleanFacts.length, mine, bought }
  })

  const visibleFacts = $derived.by(() => {
    return allCleanFacts.filter((g) => {
      if (originFilter === 'bought' && g.fact.origin !== 'bought') return false
      if (originFilter === 'mine' && g.fact.origin === 'bought') return false
      if (clearanceFilter !== 'all' && clearanceTierForLevel(g.fact.level).id !== clearanceFilter) return false
      return true
    })
  })

  let lastLens = $state<StageLens | null>(null)
  $effect(() => {
    if (lens === lastLens && (selected !== null || lens !== 'memories')) return
    lastLens = lens
    history = []
    if (lens === 'memories' && !memoryDeepLink && !activeDeepLink && selected === null && visibleFacts.length > 0) {
      selected = { kind: 'fact', shard: visibleFacts[0].fact.shard, seq: visibleFacts[0].fact.seq }
    } else if (lens === 'market') {
      void loadBoxes()
      selected = null
    } else if (lens !== 'memories') {
      selected = null
    }
  })

  let lastHandledDeepLinkNonce = 0
  $effect(() => {
    if (!memoryDeepLink || memoryDeepLink.nonce === lastHandledDeepLinkNonce) return
    lastHandledDeepLinkNonce = memoryDeepLink.nonce
    void openMemoryInWorkspace(memoryDeepLink.shard, memoryDeepLink.seq, {
      receipt: memoryDeepLink.receipt,
      cite: memoryDeepLink.cite,
      rev: memoryDeepLink.rev,
      quote: memoryDeepLink.quote,
      action: memoryDeepLink.action,
      fromRev: memoryDeepLink.fromRev,
      toRev: memoryDeepLink.toRev,
      fromPopstate: true
    })
  })

  // Keep older hydrated fragments fresh whenever SSE mutations arrive (edit, anchor, restore).
  let lastHydratePulseSeq = 0
  $effect(() => {
    const pSeq = pulse?.seq ?? 0
    if (!pSeq || pSeq === lastHydratePulseSeq || !hydratedFact) return
    lastHydratePulseSeq = pSeq
    const sh = hydratedFact.shard
    const sq = hydratedFact.seq
    void fetch(`/v1/memory-fragment?shard=${encodeURIComponent(sh)}&seq=${sq}`)
      .then((r) => (r.ok ? r.json() : null))
      .then((j: { ok?: boolean; entry?: FeedFragment } | null) => {
        if (j?.ok && j.entry && hydratedFact?.shard === sh && hydratedFact?.seq === sq) {
          hydratedFact = j.entry
        }
      })
      .catch(() => {})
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

  async function setAnchorMode(mode: 'auto' | 'manual') {
    if (policyBusy || anchorMode === mode) return
    policyBusy = true
    try {
      const r = await operatorJSON<{ ok?: boolean; error?: string }>('POST', '/v1/anchor/policy', { mode }, 'Update anchor schedule')
      if (!r || !r.ok) {
        if (r) onToast(r.data.error ?? 'Could not update anchor schedule', true)
        return
      }
      onToast(mode === 'auto' ? `Auto-seal enabled (${cadenceSec}s)` : 'Manual sealing enabled')
      await onRefresh()
    } finally {
      policyBusy = false
    }
  }

  const qsLiveAgents = $derived(dockedApps.filter((c) => isDockLiveState(c)).length)
  const qsDockedCount = $derived(dockedApps.filter((c) => c.docked || c.health === 'verified').length)
  const qsAgentDone = $derived(qsLiveAgents > 0 || qsDockedCount > 0)
  const qsMemoryDone = $derived((s.feed ?? []).some((f) => !isInternalToolRecord(f) && f.shard !== 'welcome'))
  const qsProofDone = $derived((s.receipts?.list ?? []).length > 0)
  const showQuickstart = $derived(!qsDismissed && !(qsAgentDone && qsMemoryDone && qsProofDone))

  function sanitizeNotebookSlug(raw: string): string {
    return (
      raw
        .trim()
        .toLowerCase()
        .replace(/[^a-z0-9._/-]+/g, '-')
        .replace(/^-+|-+$/g, '') || 'default'
    )
  }

  async function saveFact(e?: Event) {
    e?.preventDefault()
    const text = rememberText.trim()
    if (!text || rememberBusy) return
    rememberBusy = true
    try {
      const shard = newNotebookMode ? sanitizeNotebookSlug(newNotebookName) : rememberShard || notebookFilter || 'default'
      const r = await postJSON<{ seq?: number; shard?: string; error?: string }>('/v1/remember', {
        shard,
        text,
        level: rememberLevel,
        modality: rememberModality,
        slaDeadline: rememberModality === 'obligation' && rememberSla.trim() ? rememberSla.trim() : undefined,
        autoAnchor: false
      })
      if (!r.ok) {
        onToast(r.data.error ?? 'Could not save', true)
        return
      }
      rememberText = ''
      rememberSla = ''
      if (newNotebookMode) {
        rememberShard = r.data.shard || shard
        newNotebookName = ''
        newNotebookMode = false
      }
      await onRefresh()
      if (r.data.seq) selectNode({ kind: 'fact', shard: r.data.shard || shard, seq: r.data.seq })
      const tierLbl = clearanceTierForLevel(rememberLevel).label
      onToast(
        anchorMode === 'auto'
          ? `Saved in ${prettyMemoryName(r.data.shard || shard)} (${tierLbl}) · ready for agents`
          : `Saved in ${prettyMemoryName(r.data.shard || shard)} (${tierLbl}) · saved locally`
      )
    } finally {
      rememberBusy = false
    }
  }

  function prefillQuickstartMemory(sample: string) {
    rememberText = sample
    rememberInputEl?.focus()
  }

  async function runQuickstartProof() {
    if (qsProving) return
    const existingTok = (s.receipts?.list ?? []).find((r) => r.token)?.token
    if (existingTok) {
      verifyInput = existingTok
      onSelectLens('verify')
      await verifyTokenOrJson(existingTok)
      return
    }
    const cleanFeed = (s.feed ?? []).filter((f) => !isInternalToolRecord(f))
    const targetFact = cleanFeed.find((f) => f.shard !== 'welcome') ?? cleanFeed[0]
    if (!targetFact) {
      prefillQuickstartMemory('Production Postgres migrations must run with lock_timeout=30s and a rollback script.')
      onToast('Save a rule first, then generate your proof')
      return
    }
    qsProving = true
    try {
      const askRes = await postJSON<{ grounded?: boolean; receiptToken?: string; error?: string }>('/v1/playground/ask', {
        question: firstLine(targetFact.text, 120),
        mode: 'local',
        scope: 'all',
        notebook: targetFact.shard
      })
      const tok = askRes.data.receiptToken
      if (!askRes.ok || !tok) {
        onToast(askRes.data.error ?? 'Open Playground to test your memory first', true)
        onSelectLens('playground')
        return
      }
      await onRefresh()
      verifyInput = tok
      onSelectLens('verify')
      await verifyTokenOrJson(tok)
      onToast('Proof ready · try clicking "Tamper 1 byte & re-verify"')
    } finally {
      qsProving = false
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
    if (!brc100Gate.allowed) {
      brc100Prompt =
        brc100Gate.reason ??
        'BRC-100 Wallet required to sign on-chain seals — connect to approve transactions.'
      return
    }
    const targets = shard
      ? [shard]
      : Array.from(new Set((s.feed ?? []).filter((f) => !f.anchorTxid && !f.settled).map((f) => f.shard))).slice(0, 6)
    if (targets.length === 0) return
    anchoring = true
    try {
      for (const sh of targets) {
        const r = await operatorJSON('POST', '/v1/tools/anchor', { shard: sh }, `Seal ${prettyMemoryName(sh)}`)
        if (!r) return
        if (r.status === 409) {
          brc100Prompt = r.data.error ?? 'Connect BRC-100 Wallet to sign seals.'
          return
        }
        if (!r.ok) {
          onToast(r.data.error ?? 'Sealing failed', true)
          return
        }
      }
      brc100Prompt = null
      onToast('Sealed & ready to prove')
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
      await verifyBundleObject(res.bundle, false)
      onToast(`Downloaded ${fname}`)
      await onRefresh()
    } finally {
      proving = false
    }
  }

  async function verifyBundleObject(bundle: Record<string, unknown>, stayInVerify = true) {
    verifyBusy = true
    verifyErr = ''
    try {
      const r = await fetch('/v1/verify/bundle', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'X-Nektar-CSRF': '1' },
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
        claimProofsVerified?: boolean | number
        premiseAncestorsVerified?: number
        trustReport?: VerifyReceiptPayload['trustReport']
        verifiedSpans?: Array<{ start: number; end: number; sourceIndex: number; text?: string }>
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
          claimProofsVerified: j.claimProofsVerified,
          premiseAncestorsVerified: j.premiseAncestorsVerified,
          trustReport: j.trustReport,
          verifiedSpans: j.verifiedSpans,
          sources: cites.map((c, idx) => ({
            index: idx + 1,
            shard: c.shard,
            seq: c.seq,
            snippet: c.preview,
            settled: Boolean(c.blockHeight && c.blockHeight > 0),
            anchorTxid: c.anchorTxId,
            blockHeight: c.blockHeight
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
      tamperActive = false
      lastCleanToken = clean
    } finally {
      verifyBusy = false
    }
  }

  let tamperActive = $state(false)
  let lastCleanToken = $state('')

  async function tamperCurrentProof() {
    const tok = externalVerify?.token || lastCleanToken
    if (!tok || verifyBusy) return
    verifyBusy = true
    verifyErr = ''
    try {
      let res = await proveReceiptBundle({ token: tok })
      if (!res.ok && res.error && res.error.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ token: tok, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not export bundle for tamper check', true)
        return
      }
      const mutated = JSON.parse(JSON.stringify(res.bundle)) as Record<string, unknown>
      const receiptObj = mutated.receipt as Record<string, unknown> | undefined
      if (receiptObj && typeof receiptObj.answer === 'string') {
        const origAns = receiptObj.answer
        receiptObj.answer = origAns.includes('$500') ? origAns.replace('$500', '$5000') : `${origAns} [tampered]`
      }
      if (typeof mutated.answer === 'string') {
        const origAns = mutated.answer
        mutated.answer = origAns.includes('$500') ? origAns.replace('$500', '$5000') : `${origAns} [tampered]`
      }
      const citations = mutated.citations
      if (Array.isArray(citations) && citations.length > 0 && typeof citations[0]?.preview === 'string') {
        const orig = citations[0].preview as string
        citations[0].preview = orig.includes('$500') ? orig.replace('$500', '$5000') : `${orig} [tampered]`
      } else if (citations && typeof citations === 'object') {
        const entries = Object.values(citations as Record<string, Record<string, unknown>>)
        if (entries.length > 0 && entries[0]) {
          const rawData = entries[0].data
          if (typeof rawData === 'string' && rawData.length > 0) {
            try {
              const decoded = atob(rawData)
              entries[0].data = btoa(`${decoded} [tampered]`)
            } catch {
              entries[0].data = `${rawData.slice(0, -1)}${rawData.endsWith('A') ? 'B' : 'A'}`
            }
          }
          if (typeof entries[0].hdp === 'string' && entries[0].hdp.length > 2) {
            entries[0].hdp = `${entries[0].hdp.startsWith('0') ? '1' : '0'}${entries[0].hdp.slice(1)}`
          }
        }
      }
      if (typeof mutated.bundleHash === 'string' && mutated.bundleHash.length > 2) {
        mutated.bundleHash = `${mutated.bundleHash.startsWith('0') ? '1' : '0'}${mutated.bundleHash.slice(1)}`
      }
      lastCleanToken = tok
      await verifyBundleObject(mutated, true)
      tamperActive = true
    } finally {
      verifyBusy = false
    }
  }

  async function restoreCleanProof() {
    if (!lastCleanToken || verifyBusy) return
    tamperActive = false
    verifyInput = lastCleanToken
    await verifyTokenOrJson(lastCleanToken)
  }

  async function askMarket(e?: Event, overrideQuestion?: string) {
    e?.preventDefault()
    const q = (overrideQuestion ?? '').trim()
    if (!q || marketBusy) return
    if (!brc100Gate.allowed) {
      onToast(brc100Gate.reason ?? 'Connect BRC-100 Wallet to post buyer bids', true)
      onOpenWalletSheet()
      return
    }
    marketBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; mode?: string; error?: string }>('/v1/tools/buyCapsule', {
        question: q,
        domains: ['general'],
        maxSats: 150
      })
      if (r.status === 409) {
        onToast(r.data.error ?? 'Connect BRC-100 Wallet to sign', true)
        onOpenWalletSheet()
        return
      }
      if (!r.ok || r.data.ok === false) {
        onToast(r.data.error ?? 'Market request failed', true)
        return
      }
      onToast('Buyer request posted to connected hubs')
      await onRefresh()
    } finally {
      marketBusy = false
    }
  }

  function openShelfForShard(shard: string) {
    marketHighlightShard = shard
    onSelectLens('market')
  }

  type OpenMemoryOpts = {
    receipt?: string
    cite?: number
    rev?: string
    quote?: string
    action?: MemoryDeepLinkAction
    fromRev?: number
    toRev?: number
    fromPopstate?: boolean
  }

  let localDeepLinkNonce = 10_000

  async function openMemoryInWorkspace(shard: string, seq?: number, opts?: OpenMemoryOpts) {
    const cleanShard = (shard || '').trim()
    if (!cleanShard) return
    const switchedLens = lens !== 'memories'
    originFilter = 'all'
    if (notebookFilter && notebookFilter !== cleanShard) onNotebookFilterChange('')
    if (switchedLens) onSelectLens('memories')

    const nextLink: MemoryDeepLink | null =
      opts?.receipt || opts?.rev || opts?.quote || opts?.action || opts?.fromRev || opts?.toRev
        ? {
            shard: cleanShard,
            seq,
            rev: opts.rev,
            receipt: opts.receipt,
            cite: opts.cite,
            quote: opts.quote,
            action: opts.action,
            fromRev: opts.fromRev,
            toRev: opts.toRev,
            nonce: ++localDeepLinkNonce
          }
        : null
    activeDeepLink = nextLink

    const list = [...(remoteFeed ?? []), ...(s.feed ?? [])]
    const hit =
      (seq ? list.find((f) => f.shard === cleanShard && f.seq === seq) : null) ??
      (!seq ? list.find((f) => f.shard === cleanShard) : null)

    if (hit) {
      hydratedFact = null
      selectNode({ kind: 'fact', shard: hit.shard, seq: hit.seq }, false, true)
      if (!opts?.fromPopstate) {
        onNavigateUrl?.(
          buildMemoryHref({
            shard: hit.shard,
            seq: hit.seq,
            receipt: opts?.receipt,
            cite: opts?.cite,
            rev: opts?.rev,
            quote: opts?.quote,
            action: opts?.action,
            fromRev: opts?.fromRev,
            toRev: opts?.toRev
          }),
          switchedLens
        )
      }
      return
    }

    // Fragment is older than the top-60 feed (or shard-only deep link) — hydrate on demand!
    const reqId = ++hydrateReqId
    try {
      const qs = new URLSearchParams({ shard: cleanShard })
      if (seq && seq > 0) qs.set('seq', String(seq))
      const r = await fetch(`/v1/memory-fragment?${qs.toString()}`)
      if (reqId !== hydrateReqId) return
      if (!r.ok) {
        onToast(`Memory ${seq ? `${cleanShard}#${seq}` : cleanShard} was not found`, true)
        return
      }
      const j = (await r.json()) as { ok?: boolean; entry?: FeedFragment }
      if (!j.ok || !j.entry) {
        onToast(`Memory ${seq ? `${cleanShard}#${seq}` : cleanShard} unavailable`, true)
        return
      }
      hydratedFact = j.entry
      if (activeDeepLink && !activeDeepLink.seq) {
        activeDeepLink = { ...activeDeepLink, seq: j.entry.seq }
      }
      selectNode({ kind: 'fact', shard: j.entry.shard, seq: j.entry.seq }, false, true)
      if (!opts?.fromPopstate) {
        onNavigateUrl?.(
          buildMemoryHref({
            shard: j.entry.shard,
            seq: j.entry.seq,
            receipt: opts?.receipt,
            cite: opts?.cite,
            rev: opts?.rev,
            quote: opts?.quote,
            action: opts?.action,
            fromRev: opts?.fromRev,
            toRev: opts?.toRev
          }),
          switchedLens
        )
      }
    } catch {
      if (reqId === hydrateReqId) {
        onToast(`Could not load memory ${cleanShard}`, true)
      }
    }
  }

  function inspectReceiptInVerify(tok: string) {
    if (!tok) return
    const switchedLens = lens !== 'verify'
    verifyInput = tok
    if (switchedLens) onSelectLens('verify')
    onNavigateUrl?.(buildLensHref('verify', { verifyToken: tok }), switchedLens)
    void verifyTokenOrJson(tok)
  }

  function testMemoryInPlayground(shard: string) {
    onSelectLens('playground')
    onPlaygroundMemoryChange?.(shard)
    onToast(`Playground scoped to ${prettyMemoryName(shard)}`)
  }

  function isSelected(n: ThreadNode): boolean {
    if (!selected || !n || selected.kind !== n.kind) return false
    if (selected.kind === 'fact' && n.kind === 'fact') return selected.shard === n.shard && selected.seq === n.seq
    if (selected.kind === 'proof' && n.kind === 'proof') return selected.key === n.key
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

{#if lens === 'playground'}
  <PlaygroundView
    {s}
    {dockedApps}
    {pulse}
    initialTab={playgroundTab}
    initialTabSeq={playgroundTabSeq}
    scopedMemory={playgroundMemory}
    onClearScopedMemory={() => onPlaygroundMemoryChange?.('')}
    onTabChange={onPlaygroundTabChange}
    {marketEnabled}
    {theme}
    onOpenMemory={(sh, seq, opts) => void openMemoryInWorkspace(sh, seq, opts)}
    onInspectReceipt={inspectReceiptInVerify}
    {onOpenAppsSheet}
    {onRefreshDock}
    onAskMarket={async (q) => {
      onSelectLens('market')
      await askMarket(undefined, q)
    }}
    {onRefresh}
    {onToast}
  />
{:else if lens === 'metrics'}
  <TelemetryDashboard {onRefresh} {onToast} />
{:else if lens === 'verify'}
  <section class="verify-solo" aria-label="Verify cryptographic proof">
    <form
      class="omnibar"
      onsubmit={(e) => {
        e.preventDefault()
        void verifyTokenOrJson(verifyInput)
      }}
    >
      <label class="sr-only" for="verify-input">Proof code or receipt JSON</label>
      <input
        id="verify-input"
        type="text"
        class="omni-in"
        bind:value={verifyInput}
        placeholder="Paste a proof code (nektarr1.) or drop a .receipt.json file…"
        disabled={verifyBusy}
      />
      <button type="button" class="sub-btn" disabled={verifyBusy} onclick={() => verifyPickerEl?.click()}>
        Choose file
      </button>
      {#if verifyInput.trim()}
        <button type="submit" class="omni-go" disabled={verifyBusy}>{verifyBusy ? '…' : 'Verify'}</button>
      {/if}
    </form>

    {#if verifyErr}
      <p class="bad sm">{verifyErr}</p>
    {/if}

    {#if verifySamples.length > 0}
      <div class="sample-row" role="group" aria-label="Sample local receipts">
        <span class="mut sm">Inspect local proof:</span>
        {#each verifySamples as sample, idx (sample.id)}
          {#if idx > 0}<span class="mut sm" aria-hidden="true">·</span>{/if}
          <button
            type="button"
            class="sample-btn"
            class:active={externalVerify?.token === sample.token && !tamperActive}
            onclick={() => {
              tamperActive = false
              verifyInput = sample.token
              void verifyTokenOrJson(sample.token)
            }}
          >
            {sample.label}
          </button>
        {/each}
        {#if externalVerify && (externalVerify.token || lastCleanToken)}
          <span class="mut sm" aria-hidden="true">·</span>
          {#if tamperActive}
            <button type="button" class="sample-btn active" disabled={verifyBusy} onclick={() => void restoreCleanProof()}>
              Restore original
            </button>
          {:else}
            <button type="button" class="sample-btn bad-sample" disabled={verifyBusy} onclick={() => void tamperCurrentProof()}>
              Tamper 1 byte &amp; re-verify
            </button>
          {/if}
        {/if}
      </div>
    {/if}

    {#if tamperActive && externalVerify}
      <div class="tamper-banner" role="status" data-testid="tamper-demo-banner">
        <strong>Tamper demo active:</strong> 1 byte of the saved answer was altered, so the cryptographic proof rejected it.
      </div>
    {/if}

    {#if externalVerify}
      <ReceiptXRay
        data={externalVerify.data}
        token={externalVerify.token}
        verifyUrl={externalVerify.url}
        stampAnimate
        onOpenSource={(shard, seq) =>
          void openMemoryInWorkspace(shard, seq, { receipt: externalVerify?.token || undefined })
        }
        onOpenMemory={(shard, seq) => void openMemoryInWorkspace(shard, seq)}
        {onRefresh}
        {onToast}
      />
    {:else}
      <button type="button" class="drop-area" onclick={() => verifyPickerEl?.click()}>
        <svg viewBox="0 0 120 36" width="120" height="36" class="drop-chain" aria-hidden="true">
          <line x1="26" y1="18" x2="52" y2="18" stroke="currentColor" stroke-width="1.5" stroke-dasharray="3 3" />
          <line x1="68" y1="18" x2="94" y2="18" stroke="currentColor" stroke-width="1.5" stroke-dasharray="3 3" />
          <circle cx="18" cy="18" r="7" fill="none" stroke="currentColor" stroke-width="1.6" />
          <circle cx="60" cy="18" r="7" fill="none" stroke="currentColor" stroke-width="1.6" />
          <circle cx="102" cy="18" r="7" fill="none" stroke="currentColor" stroke-width="1.6" />
        </svg>
        <strong>Drop a .receipt.json proof file here</strong>
        <span>Checks offline that the answer matches your saved memories and nothing was edited.</span>
      </button>
    {/if}
  </section>
{:else if lens === 'market' && marketEnabled}
  <section class="market-solo" aria-label="Market dashboard">
    <MarketDashboard
      {s}
      {boxes}
      {anchoring}
      {complianceMode}
      highlightShard={marketHighlightShard}
      onAnchorShard={(sh) => anchorShard(sh)}
      onOpenMemory={openMemoryInWorkspace}
      onInspectReceipt={inspectReceiptInVerify}
      onOpenPolicySettings={onOpenSettingsSheet}
      {onOpenWalletSheet}
      {onRefresh}
      {onToast}
    />
  </section>
{:else}
  {#if lens === 'memories'}
    <AgentStatusStrip
      clients={dockedApps}
      latestEvent={s.xray?.[0] ?? null}
      {onOpenAppsSheet}
      onOpenPlaygroundDocks={() => {
        onPlaygroundTabChange?.('docks')
        onSelectLens('playground')
      }}
      onOpenLiveWire={() => {
        onPlaygroundTabChange?.('wire')
        onSelectLens('playground')
      }}
      {onRefreshDock}
      {onToast}
    />
    {#if showQuickstart}
      <QuickstartStoryCard
        agentDone={qsAgentDone}
        memoryDone={qsMemoryDone}
        proofDone={qsProofDone}
        liveAgentCount={qsLiveAgents}
        dockedCount={qsDockedCount}
        provingBusy={qsProving}
        onConnectAgent={onOpenAppsSheet}
        onTrySampleMemory={prefillQuickstartMemory}
        onProveDemo={() => void runQuickstartProof()}
        onDismiss={dismissQuickstart}
      />
    {/if}
  {/if}
  <div class="split">
    <section class="list-col" aria-label="Memories list">
      {#if lens === 'memories'}
        <!-- Capture Omnibar -->
        <form class="omnibar" onsubmit={saveFact}>
          {#if newNotebookMode}
            <input
              type="text"
              class="nb-new-in mono"
              bind:value={newNotebookName}
              placeholder="new-notebook"
              aria-label="New notebook name"
              data-testid="capture-new-notebook-input"
              disabled={rememberBusy}
            />
            <button
              type="button"
              class="omni-ico nb-cancel"
              title="Use existing notebook"
              aria-label="Cancel new notebook"
              onclick={() => {
                newNotebookMode = false
                newNotebookName = ''
              }}
            >
              ×
            </button>
          {:else}
            <select
              class="nb-target-sel mono"
              value={rememberShard}
              aria-label="Target notebook"
              data-testid="capture-notebook-select"
              disabled={rememberBusy}
              onchange={(e) => {
                const v = e.currentTarget.value
                if (v === '__new__') {
                  newNotebookMode = true
                  newNotebookName = ''
                } else {
                  rememberShard = v
                }
              }}
            >
              {#if !notebooks.some((n) => n.id === 'default')}
                <option value="default">in default</option>
              {/if}
              {#each notebooks as nb (nb.id)}
                <option value={nb.id}>in {nb.name}</option>
              {/each}
              <option value="__new__">+ New notebook…</option>
            </select>
          {/if}
          <label class="sr-only" for="remember-input">Remember a fact</label>
          <input
            id="remember-input"
            bind:this={rememberInputEl}
            type="text"
            class="omni-in"
            bind:value={rememberText}
            placeholder="Save a note, project rule, or fix for your agents…"
            disabled={rememberBusy}
          />
          <button
            type="button"
            class="omni-ico"
            class:on={rememberOptsOpen || rememberModality !== 'fact' || rememberLevel !== 0}
            onclick={() => (rememberOptsOpen = !rememberOptsOpen)}
            title="Capture options (kind, visibility, deadline)"
            aria-label="Capture options"
            aria-expanded={rememberOptsOpen}
            data-testid="remember-options-toggle"
          >
            <svg viewBox="0 0 24 24" width="15" height="15" aria-hidden="true">
              <path d="M4 7h10M18 7h2M4 12h4M12 12h8M4 17h12M20 17h0" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
              <circle cx="16" cy="7" r="2" fill="none" stroke="currentColor" stroke-width="1.6" />
              <circle cx="10" cy="12" r="2" fill="none" stroke="currentColor" stroke-width="1.6" />
              <circle cx="18" cy="17" r="2" fill="none" stroke="currentColor" stroke-width="1.6" />
            </svg>
          </button>
          <button
            type="button"
            class="omni-ico"
            onclick={() => {
              onPlaygroundMemoryChange?.(notebookFilter || '')
              onPlaygroundTabChange?.('chat')
              onSelectLens('playground')
            }}
            title="Test memories in Playground"
            aria-label="Test in Playground"
          >
            <svg viewBox="0 0 24 24" width="15" height="15" aria-hidden="true">
              <path d="M8 6l10 6-10 6V6z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" />
            </svg>
          </button>
          <button
            type="button"
            class="omni-ico"
            class:on={filterOpen || Boolean(searchQuery.trim())}
            onclick={() => { filterOpen = !filterOpen; if (filterOpen) importOpen = false }}
            title="Search memories"
            aria-label="Filter memories"
          >
            <svg viewBox="0 0 24 24" width="15" height="15" aria-hidden="true">
              <circle cx="11" cy="11" r="7" fill="none" stroke="currentColor" stroke-width="1.8" />
              <path d="M20 20l-3.5-3.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
            </svg>
          </button>
          <button
            type="button"
            class="omni-ico"
            class:on={importOpen}
            onclick={() => { importOpen = !importOpen; if (importOpen) filterOpen = false }}
            title="Import files, URL, or .nkt capsule"
            aria-label="Import"
          >
            <svg viewBox="0 0 24 24" width="15" height="15" aria-hidden="true">
              <path d="M12 5v14M5 12h14" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" />
            </svg>
          </button>
          {#if rememberText.trim()}
            <button type="submit" class="omni-go" disabled={rememberBusy}>{rememberBusy ? '…' : 'Save'}</button>
          {/if}
        </form>

        {#if rememberOptsOpen}
          <div class="sub-bar cap-opts" data-testid="remember-options-drawer">
            <label class="cap-lbl xs mut">
              <span>Kind</span>
              <select
                id="remember-modality"
                class="omni-lvl"
                bind:value={rememberModality}
                disabled={rememberBusy}
                data-testid="remember-modality-select"
              >
                <option value="fact">Fact</option>
                <option value="hypothesis">Draft / Note</option>
                <option value="obligation">Rule / Must-do</option>
              </select>
            </label>
            <label class="cap-lbl xs mut">
              <span>Visibility</span>
              <select
                id="remember-clearance"
                class="omni-lvl"
                bind:value={rememberLevel}
                disabled={rememberBusy}
                data-testid="remember-clearance-select"
              >
                {#each CLEARANCE_TIERS as tier (tier.id)}
                  <option value={tier.level}>{tier.label}</option>
                {/each}
              </select>
            </label>
            {#if rememberModality === 'obligation'}
              <input
                id="remember-sla"
                type="text"
                class="sub-in mono"
                bind:value={rememberSla}
                placeholder="Optional deadline (e.g. before deploy)…"
                aria-label="Rule deadline"
                disabled={rememberBusy}
              />
            {/if}
          </div>
        {/if}

        {#if !preCommitCheck.consistent && preCommitCheck.reason}
          <div class="precommit-warn" role="alert" data-testid="precommit-conflict-warn">
            <strong class="amber xs">Conflicts with an earlier memory</strong>
            <div class="pc-row xs">
              <span class="ink2">{preCommitCheck.reason}</span>
              {#if preCommitCheck.conflictingShard && preCommitCheck.conflictingSeq}
                <button
                  type="button"
                  class="pc-link mono"
                  onclick={() =>
                    selectNode({
                      kind: 'fact',
                      shard: preCommitCheck.conflictingShard!,
                      seq: preCommitCheck.conflictingSeq!
                    })
                  }
                >
                  Inspect {preCommitCheck.conflictingShard}#{preCommitCheck.conflictingSeq} →
                </button>
              {/if}
            </div>
          </div>
        {/if}

        <!-- Compact Seal Heartbeat & Cadence Control (Auto 20s vs Manual + Seal Now) -->
        <div class="seal-bar" role="region" aria-label="Anchor schedule">
          <div class="sb-left">
            {#if queuedCount > 0}
              <svg viewBox="0 0 16 16" width="16" height="16" class="cadence-ring" aria-hidden="true">
                <circle cx="8" cy="8" r="6" class="cr-bg" />
                {#if anchorMode === 'auto'}
                  <circle cx="8" cy="8" r="6" class="cr-fg" stroke-dasharray={ringCirc} stroke-dashoffset={ringOffset} />
                {/if}
              </svg>
              <span class="sb-status">
                <strong class="amber num">{queuedCount} {queuedCount === 1 ? 'note' : 'notes'} ready locally</strong>
                <span class="mut">
                  {#if anchorMode === 'auto' && brc100Gate.allowed}
                    {#if s.governance?.strictGroundedProxy}
                      · strict proxy waits for seal ({countdownSec}s)
                    {:else}
                      · sealing on-chain in <span class="mono">{countdownSec}s</span>
                    {/if}
                  {:else}
                    · seal on-chain to export proofs
                  {/if}
                </span>
              </span>
            {:else}
              <span class="sealed-dot" aria-hidden="true"></span>
              <span class="sb-status mut">All memories verified on-chain</span>
            {/if}
          </div>

          <div class="sb-right">
            <div class="seg" role="group" aria-label="Anchoring mode">
              <button
                type="button"
                class:on={anchorMode === 'auto'}
                aria-pressed={anchorMode === 'auto'}
                disabled={policyBusy}
                onclick={() => void setAnchorMode('auto')}
              >
                Auto {cadenceSec}s
              </button>
              <button
                type="button"
                class:on={anchorMode === 'manual'}
                aria-pressed={anchorMode === 'manual'}
                disabled={policyBusy}
                onclick={() => void setAnchorMode('manual')}
              >
                Manual
              </button>
            </div>
            {#if queuedCount > 0}
              <button type="button" class="seal-now" disabled={anchoring} onclick={() => void anchorShard()}>
                {anchoring ? 'Sealing…' : 'Seal now'}
              </button>
            {/if}
          </div>
        </div>

        {#if brc100Prompt && !brc100Gate.allowed}
          <div class="brc-gate-bar" role="status" aria-live="polite">
            <span class="bg-dot" aria-hidden="true"></span>
            <span class="bg-txt sm">{brc100Prompt}</span>
            <div class="bg-acts">
              <button type="button" class="seal-now" onclick={onOpenWalletSheet}>Connect BRC-100</button>
              <button type="button" class="bg-dismiss" onclick={() => (brc100Prompt = null)} aria-label="Dismiss wallet prompt">×</button>
            </div>
          </div>
        {/if}

        {#if filterOpen}
          <div class="sub-bar">
            <input type="search" class="sub-in" bind:value={searchQuery} placeholder="Search memories…" aria-label="Search memories" />
          </div>
        {/if}

        {#if importOpen}
          <div class="sub-bar">
            <input
              type="text"
              class="sub-in"
              bind:value={importSource}
              placeholder="Paste URL or folder path…"
              aria-label="Import source URL or path"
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

        <!-- Always-Visible Notebook Pill Bar -->
        {#if notebooks.length > 1}
          <div class="nb-bar" role="group" aria-label="Filter by notebook" data-testid="notebook-pill-bar">
            <button
              type="button"
              class="nb-pill"
              class:on={!notebookFilter}
              aria-pressed={!notebookFilter}
              onclick={() => onNotebookFilterChange('')}
            >
              All <span class="mono num">{originCounts.all}</span>
            </button>
            {#each notebooks.slice(0, 10) as nb (nb.id)}
              <button
                type="button"
                class="nb-pill"
                class:on={notebookFilter === nb.id}
                aria-pressed={notebookFilter === nb.id}
                onclick={() => onNotebookFilterChange(notebookFilter === nb.id ? '' : nb.id)}
              >
                {nb.name} <span class="mono num">{nb.count}</span>
              </button>
            {/each}
          </div>
        {/if}

        <!-- Origin Scope & Visibility Filter -->
        <div class="origin-bar" role="group" aria-label="Filter memories by origin and visibility">
          {#if originCounts.bought > 0}
            <button
              type="button"
              class="ob-btn"
              class:on={originFilter === 'all'}
              aria-pressed={originFilter === 'all'}
              onclick={() => (originFilter = 'all')}
            >
              All <span class="mono num">{originCounts.all}</span>
            </button>
            <button
              type="button"
              class="ob-btn"
              class:on={originFilter === 'mine'}
              aria-pressed={originFilter === 'mine'}
              onclick={() => (originFilter = 'mine')}
            >
              Mine <span class="mono num">{originCounts.mine}</span>
            </button>
            <button
              type="button"
              class="ob-btn has-bought"
              class:on={originFilter === 'bought'}
              aria-pressed={originFilter === 'bought'}
              onclick={() => (originFilter = 'bought')}
            >
              Bought <span class="mono num">{originCounts.bought}</span>
            </button>
          {:else}
            <span class="xs mut">
              {visibleFacts.length} {visibleFacts.length === 1 ? 'note' : 'notes'}{#if notebookFilter} in <strong class="ink2">{prettyMemoryName(notebookFilter)}</strong>{/if}
            </span>
          {/if}

          <button
            type="button"
            class="ob-btn filters-btn"
            class:on={memFiltersOpen || clearanceFilter !== 'all' || asOfBlock !== null}
            aria-expanded={memFiltersOpen}
            data-testid="memories-filters-toggle"
            onclick={() => (memFiltersOpen = !memFiltersOpen)}
          >
            Filters{#if clearanceFilter !== 'all' || asOfBlock !== null} · active{/if} {memFiltersOpen ? '▴' : '▾'}
          </button>
        </div>

        {#if memFiltersOpen}
          <div class="sub-bar filters-drawer" data-testid="memories-filters-drawer">
            <label class="cap-lbl xs mut">
              <span>Visibility</span>
              <select
                id="clearance-filter"
                class="ob-sel"
                bind:value={clearanceFilter}
                data-testid="clearance-filter-select"
              >
                <option value="all">All</option>
                {#each CLEARANCE_TIERS as tier (tier.id)}
                  <option value={tier.id}>{tier.label}</option>
                {/each}
              </select>
            </label>

            {#if historicalBlocks.length > 0}
              <label class="cap-lbl xs mut">
                <span>Time travel</span>
                <select
                  id="time-travel-select"
                  class="ob-sel mono"
                  value={asOfBlock === null ? 'latest' : String(asOfBlock)}
                  onchange={(e) => {
                    const v = e.currentTarget.value
                    asOfBlock = v === 'latest' ? null : Number(v)
                  }}
                  data-testid="time-travel-select"
                  title="Time-travel memory view to a historical consensus block"
                >
                  <option value="latest">Latest</option>
                  {#each historicalBlocks as bh (bh)}
                    <option value={String(bh)}>Block #{bh.toLocaleString()}</option>
                  {/each}
                </select>
              </label>
            {/if}
          </div>
        {/if}

        {#if asOfBlock !== null}
          <div class="tt-banner" role="status" data-testid="time-travel-banner">
            <span class="amber xs mono">Historical snapshot · Block #{asOfBlock.toLocaleString()}</span>
            <button type="button" class="pc-link xs" onclick={() => (asOfBlock = null)}>Return to Latest →</button>
          </div>
        {/if}

        <!-- Clean, Unboxed Memory Rows -->
        <div class="rows" role="listbox" aria-label="Saved memories">
          {#each visibleFacts as grp (`${grp.fact.shard}#${grp.fact.seq}`)}
            {@const f = grp.fact}
            {@const info = describeFact(f)}
            {@const listed = listedByShard.get(f.shard)}
            {@const active = isSelected({ kind: 'fact', shard: f.shard, seq: f.seq })}
            <button
              type="button"
              role="option"
              aria-selected={active}
              class="mem-row"
              class:active
              onclick={() => selectNode({ kind: 'fact', shard: f.shard, seq: f.seq })}
            >
              <span class="mem-glyph" class:sealed={info.sealed} class:draft={!info.sealed} aria-hidden="true"></span>
              <div class="mr-main">
                <span class="mr-txt" class:dim={info.locked}>{info.title}</span>
                <span class="mr-sub">
                  <span>{prettyMemoryName(f.shard)}</span>
                  {#if f.retracted}
                    <span class="bad">· Retracted</span>
                  {:else if !info.sealed}
                    <span class="amber">· Local draft</span>
                  {:else if f.origin === 'bought'}
                    <span class="ok">· Bought</span>
                  {:else if listed?.active}
                    <span class="ok">· On Market</span>
                  {/if}
                  {#if f.createdAt}<span>· {agoUnix(f.createdAt)}</span>{/if}
                </span>
              </div>
            </button>
          {:else}
            <div class="empty">
              {originFilter === 'bought'
                ? 'No bought memories yet. Acquire an offer from the Market tab and it appears here immediately.'
                : 'Type above to capture your first verifiable memory.'}
            </div>
          {/each}
        </div>
      {/if}
    </section>

    <ThreadPanel
      {s}
      {seals}
      node={selected}
      {hydratedFact}
      deepLink={activeDeepLink}
      canBack={history.length > 0}
      {marketEnabled}
      {externalVerify}
      {proving}
      {anchoring}
      onBack={goBack}
      onNavigate={(next) => selectNode(next, true)}
      onOpenShelf={openShelfForShard}
      onOpenMemory={(sh, seq, opts) => void openMemoryInWorkspace(sh, seq, opts)}
      onInspectReceipt={inspectReceiptInVerify}
      onTestInPlayground={testMemoryInPlayground}
      onDismissDeepLink={() => {
        activeDeepLink = null
        onClearMemoryDeepLink?.()
        if (selected?.kind === 'fact') {
          onNavigateUrl?.(buildMemoryHref({ shard: selected.shard, seq: selected.seq }), true)
        }
      }}
      onProveFact={proveFact}
      onAnchorShard={(sh) => anchorShard(sh)}
      {onForgetFact}
      {onRefresh}
      {onToast}
    />
  </div>
{/if}

<style>
  .omni-lvl {
    background: transparent;
    border: 0;
    border-left: 1px solid var(--line);
    padding: 0 0.45rem;
    height: 24px;
    color: var(--ink2);
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    outline: none;
  }
  .omni-lvl:hover,
  .omni-lvl:focus-visible {
    color: var(--ink);
  }
  .omni-lvl option {
    background: var(--surf);
    color: var(--ink);
  }
  .ob-sel {
    margin-left: auto;
    background: transparent;
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.18rem 0.45rem;
    color: var(--ink2);
    font-size: 12px;
    cursor: pointer;
    outline: none;
  }
  .ob-sel:hover,
  .ob-sel:focus-visible {
    border-color: var(--line2);
    color: var(--ink);
  }
  .ob-sel option {
    background: var(--surf);
    color: var(--ink);
  }
  .precommit-warn {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    padding: 0.5rem 0.7rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 8px;
  }
  .pc-row {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .pc-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    cursor: pointer;
    font-size: 12px;
  }
  .pc-link:hover {
    text-decoration: underline;
  }
  .tt-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.42rem 0.65rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 7px;
  }
  .bad {
    color: var(--bad);
  }
  .hidden {
    display: none;
  }
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip: rect(0 0 0 0);
    white-space: nowrap;
  }

  /* Verify Solo Portal */
  .verify-solo {
    max-width: 720px;
    margin: 0 auto;
    padding: 2rem 1.4rem 3.2rem;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }
  .drop-area {
    padding: 3.1rem 1.5rem;
    border: 1.5px dashed var(--line2);
    border-radius: var(--radius-lg);
    background: var(--surf);
    color: var(--ink);
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 0.55rem;
    cursor: pointer;
    transition: border-color 140ms var(--ease);
  }
  .drop-area:hover {
    border-color: var(--amber);
  }
  .drop-chain {
    color: var(--mut);
    margin-bottom: 0.2rem;
  }
  .drop-area span {
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .sample-row {
    display: flex;
    align-items: center;
    justify-content: flex-start;
    gap: 0.5rem;
    flex-wrap: wrap;
    padding: 0 0.2rem;
  }
  .sample-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
  }
  .sample-btn:hover,
  .sample-btn.active {
    text-decoration: underline;
    color: var(--ink);
  }
  .sample-btn.bad-sample {
    color: var(--bad);
  }
  .sample-btn.bad-sample:hover {
    color: #fecaca;
  }
  .brc-gate-bar {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    flex-wrap: wrap;
    padding: 0.55rem 0.75rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 9px;
  }
  .bg-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .bg-txt {
    flex: 1;
    min-width: 180px;
    color: var(--ink2);
  }
  .bg-acts {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    margin-left: auto;
  }
  .bg-dismiss {
    background: none;
    border: 0;
    color: var(--mut);
    font-size: 16px;
    line-height: 1;
    cursor: pointer;
    padding: 0.1rem 0.25rem;
  }
  .bg-dismiss:hover {
    color: var(--ink);
  }

  /* Market Full-Width Terminal */
  .market-solo {
    max-width: 1320px;
    margin: 0 auto;
    padding: 1.15rem 1.4rem 3rem;
  }

  /* Split Workspace */
  .split {
    max-width: 1180px;
    margin: 0 auto;
    padding: 1.25rem 1.4rem 3rem;
    display: grid;
    grid-template-columns: minmax(0, 1.32fr) minmax(360px, 1.08fr);
    gap: 0;
    align-items: start;
  }

  .list-col {
    min-width: 0;
    padding-right: 1.5rem;
    border-right: 1px solid var(--line);
    min-height: calc(100vh - 96px);
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }

  .omnibar {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    padding: 0.25rem 0.35rem 0.25rem 0.85rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
  }
  .omnibar:focus-within {
    border-color: var(--line2);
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
    flex-shrink: 0;
  }
  .omni-ico:hover,
  .omni-ico.on {
    background: var(--surf2);
    color: var(--ink);
  }
  .omni-go {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 0.36rem 0.78rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .omni-go:disabled {
    opacity: 0.45;
  }

  /* Seal Heartbeat & Cadence Bar */
  .seal-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.65rem;
    flex-wrap: wrap;
    padding: 0.45rem 0.2rem;
    border-bottom: 1px solid var(--line);
  }
  .sb-left {
    display: flex;
    align-items: center;
    gap: 0.48rem;
    min-width: 0;
  }
  .sb-status {
    font-size: var(--text-sm);
  }
  .cadence-ring {
    transform: rotate(-90deg);
    flex-shrink: 0;
  }
  .cr-bg {
    fill: none;
    stroke: var(--line2);
    stroke-width: 1.7;
  }
  .cr-fg {
    fill: none;
    stroke: var(--amber);
    stroke-width: 1.9;
    stroke-linecap: round;
    transition: stroke-dashoffset 450ms linear;
  }
  .sealed-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
  }
  .sb-right {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }

  /* Segmented Controls */
  .seg {
    display: inline-flex;
    align-items: center;
    padding: 2px;
    border-radius: 8px;
    background: var(--bg-deep);
    border: 1px solid var(--line);
  }
  .seg button {
    border: 0;
    background: transparent;
    color: var(--mut);
    font-size: 12px;
    font-weight: 500;
    padding: 0.24rem 0.55rem;
    border-radius: 6px;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }

  .seal-now {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.28rem 0.65rem;
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .seal-now:disabled {
    opacity: 0.45;
  }

  .sub-bar {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .sub-in {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.4rem 0.68rem;
    font-size: var(--text-sm);
    flex: 1;
    min-width: 160px;
  }
  .sub-btn {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink2);
    padding: 0.36rem 0.72rem;
    font-size: var(--text-sm);
    cursor: pointer;
    white-space: nowrap;
  }
  .sub-btn:hover {
    border-color: var(--amber);
    color: var(--ink);
  }

  /* Origin Filter Bar (All | Mine | Bought) */
  .origin-bar {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    padding: 0.1rem 0.1rem 0.2rem;
  }
  .ob-btn {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 7px;
    padding: 0.25rem 0.58rem;
    color: var(--mut);
    font-size: 12.5px;
    font-weight: 500;
    cursor: pointer;
    transition: background-color 130ms var(--ease), color 130ms var(--ease), border-color 130ms var(--ease);
  }
  .ob-btn:hover {
    color: var(--ink2);
    background: var(--surf);
  }
  .ob-btn.on {
    background: var(--surf);
    border-color: var(--line2);
    color: var(--ink);
    font-weight: 600;
  }
  .ob-btn.has-bought {
    color: var(--ok);
  }
  .ob-btn span {
    font-size: 11.5px;
    opacity: 0.78;
  }

  /* Clean Unboxed List Rows (Zero left accent bars, zero tag soup) */
  .rows {
    display: flex;
    flex-direction: column;
    gap: 2px;
  }
  .mem-row {
    width: 100%;
    display: grid;
    grid-template-columns: 14px minmax(0, 1fr);
    gap: 0.65rem;
    align-items: start;
    padding: 0.78rem 0.85rem;
    border: 1px solid transparent;
    border-radius: 9px;
    background: transparent;
    color: var(--ink);
    text-align: left;
    cursor: pointer;
    transition: background-color 120ms var(--ease), border-color 120ms var(--ease);
  }
  .mem-row:hover {
    background: var(--row-hover);
  }
  .mem-row.active {
    background: var(--surf);
    border-color: var(--line2);
  }

  .mem-glyph {
    width: 8px;
    height: 8px;
    margin-top: 6px;
    border-radius: 50%;
    justify-self: center;
  }
  .mem-glyph.sealed {
    background: var(--ok);
  }
  .mem-glyph.draft {
    border: 1.8px solid var(--amber);
    background: transparent;
  }

  .mr-main {
    display: flex;
    flex-direction: column;
    gap: 0.24rem;
    min-width: 0;
  }
  .mr-txt {
    font-size: var(--text-body);
    line-height: 1.48;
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
    gap: 0.38rem;
    font-size: 12.5px;
    color: var(--mut);
    flex-wrap: wrap;
  }

  .empty {
    padding: 2.2rem 0.5rem;
    color: var(--mut);
    font-size: var(--text-sm);
  }

  .cap-opts,
  .filters-drawer {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.65rem 1rem;
  }
  .cap-lbl {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
  }
  .filters-btn {
    margin-left: auto;
  }
  .nb-target-sel {
    max-width: 132px;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink2);
    font-size: 12px;
    padding: 0.28rem 0.45rem;
    cursor: pointer;
    flex-shrink: 0;
  }
  .nb-new-in {
    width: 118px;
    background: var(--bg-deep);
    border: 1px solid var(--amber);
    border-radius: 7px;
    color: var(--ink);
    font-size: 12px;
    padding: 0.28rem 0.48rem;
    outline: none;
    flex-shrink: 0;
  }
  .nb-cancel {
    width: 24px;
    height: 24px;
    font-size: 14px;
  }
  .nb-bar {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    flex-wrap: wrap;
  }
  .nb-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    padding: 0.22rem 0.56rem;
    border-radius: 7px;
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--mut);
    font-size: 12px;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .nb-pill:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .nb-pill.on {
    border-color: var(--amber-line);
    background: var(--amber-soft);
    color: var(--ink);
    font-weight: 600;
  }
  .tamper-banner {
    padding: 0.65rem 0.85rem;
    border-radius: var(--radius);
    border: 1px solid var(--bad-line);
    background: var(--bad-soft);
    color: var(--bad-ink);
    font-size: var(--text-sm);
  }
  .ink2 {
    color: var(--ink2);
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
    .market-solo {
      padding: 0.9rem 0.9rem 2.5rem;
    }
    .split {
      grid-template-columns: 1fr;
      padding: 1rem 1rem 3rem;
    }
    .list-col {
      padding-right: 0;
      border-right: 0;
      min-height: 0;
    }
  }
</style>
