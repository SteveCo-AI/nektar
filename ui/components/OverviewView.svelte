<script lang="ts">
  import type {
    DealFeedEntry,
    DockClient,
    FeedFragment,
    NavTab,
    PulseSignal,
    Receipt,
    RoleMode,
    State,
    VerifyReceiptPayload
  } from '../lib/types'
  import { postJSON } from '../lib/api'
  import { agoMs, agoUnix, firstLine, fmtCompactSats, fmtSats, prettyMemoryName } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'
  import type { MemoryDrawerTab } from './MemoryDrawer.svelte'

  interface Props {
    s: State
    roleMode: RoleMode
    live: boolean
    pulse: PulseSignal | null
    dockedApps: DockClient[]
    onNavigate: (t: NavTab) => void
    onOpenMemoriesTab: (listTab: 'memories' | 'receipts') => void
    onRoleModeChange: (m: RoleMode) => void
    onOpenRepo: (repo: string, path?: string, tab?: MemoryDrawerTab) => void
    onInspectMemory: (m: FeedFragment) => void
    onInspectReceipt: (r: Receipt) => void
    onInspectDeal: (d: DealFeedEntry) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    roleMode,
    live,
    pulse,
    dockedApps,
    onNavigate,
    onOpenMemoriesTab,
    onRoleModeChange,
    onOpenRepo,
    onInspectMemory,
    onInspectReceipt,
    onInspectDeal,
    onRefresh,
    onToast
  }: Props = $props()

  let copiedFundAddr = $state(false)
  let hideSetupStrip = $state(false)

  const setupSteps = $derived.by(() => {
    const hasReceipt = (s.receipts?.count ?? 0) > 0 || (s.memory?.records ?? 0) > 0
    const funded = isDesktopCustody || Boolean(s.treasury?.funded) || (s.treasury?.sats ?? 0) > 0
    const docked = connectedApps.length > 0
    return [
      { id: 'recall', label: 'Grounded Recall', done: hasReceipt, tab: 'memories' as NavTab },
      { id: 'fund', label: s.network === 'testnet' ? 'Fund / Free Testnet Sats' : 'Fund via BSV Desktop', done: funded, tab: 'wallet' as NavTab },
      { id: 'dock', label: docked ? `${connectedApps.length} AI App${connectedApps.length === 1 ? '' : 's'} Docked` : 'Connect AI App', done: docked, tab: 'apps' as NavTab }
    ]
  })
  const showSetupStrip = $derived(!hideSetupStrip && setupSteps.some((st) => !st.done))

  async function copyFundAddr() {
    if (!s.treasury.address) return
    await navigator.clipboard.writeText(s.treasury.address).catch(() => {})
    copiedFundAddr = true
    onToast('Deposit address copied')
    setTimeout(() => (copiedFundAddr = false), 1500)
  }

  let query = $state('')
  let busy = $state(false)
  let barError = $state('')
  let verifyResult = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let pulseFlash = $state(false)
  let lastEventLabel = $state('Memories ready — ask to issue verified Receipts')
  let flashTimer: ReturnType<typeof setTimeout> | null = null
  let lastPulseSeq = 0

  $effect(() => {
    if (!pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    pulseFlash = true
    const ev = pulse.event || 'activity'
    if (ev.includes('anchor')) lastEventLabel = 'On-chain Merkle anchor updated'
    else if (ev.includes('deal')) lastEventLabel = 'Capsule trade settled'
    else if (ev.includes('box')) lastEventLabel = 'WASM Box updated'
    else if (ev.includes('dock')) lastEventLabel = 'AI app connection updated'
    else if (ev.includes('remember') || ev.includes('repo')) lastEventLabel = 'New Memory revision committed'
    else lastEventLabel = `Live event: ${ev}`
    if (flashTimer) clearTimeout(flashTimer)
    flashTimer = setTimeout(() => (pulseFlash = false), 1400)
  })

  const connectedApps = $derived(dockedApps.filter((a) => a.docked))
  const detectedApps = $derived(dockedApps.filter((a) => a.detected && !a.docked))
  const isDesktopCustody = $derived((s.treasury.walletMode ?? 'embedded') === 'client')
  const memoryCount = $derived(Math.max(s.repos?.length ?? 0, s.memory?.shards ?? 0))
  const anchoredCount = $derived(s.memory?.anchored ?? 0)
  const receiptCount = $derived(Math.max(s.receipts?.count ?? 0, (s.receipts?.list ?? []).length))
  const receiptList = $derived((s.receipts?.list ?? []).slice(0, 5))
  const localReceiptCountByShard = $derived.by(() => {
    const counts = new Map<string, number>()
    for (const r of s.receipts?.list ?? []) {
      for (const sh of new Set(r.shards)) {
        counts.set(sh, (counts.get(sh) ?? 0) + 1)
      }
    }
    return counts
  })
  const dealList = $derived((s.automation?.deals ?? []).slice(0, 5))
  const recentRepos = $derived((s.repos ?? []).slice().sort((a, b) => (b.updatedAt || 0) - (a.updatedAt || 0)).slice(0, 5))
  const activeListings = $derived((s.market ?? []).filter((m) => m.active).length)

  // Left-side visual nodes for the Living Nektar Core SVG (real docked apps, up to 3)
  const visualApps = $derived.by(() => {
    const picked = connectedApps.slice(0, 3).map((a) => ({ label: a.label.replace(/\s+CLI$/i, ''), active: true }))
    if (picked.length > 0) return picked
    if (detectedApps.length > 0) {
      return detectedApps.slice(0, 2).map((a) => ({ label: a.label.replace(/\s+CLI$/i, ''), active: false }))
    }
    return [{ label: 'Connect AI app', active: false }]
  })

  async function runQuickAsk(e?: Event) {
    e?.preventDefault()
    const q = query.trim()
    if (!q || busy) return
    busy = true
    barError = ''
    verifyResult = null
    try {
      if (q.startsWith('nektarr1.') || q.startsWith('nektarx1.')) {
        await verifyToken(q)
        return
      }
      const rec = await postJSON<{
        items?: Array<{ shard: string; seq: number; text?: string }>
        results?: Array<{ shard: string; seq: number; text?: string }>
      }>('/v1/tools/recall', { query: q, limit: 4 })
      if (!rec.ok) {
        barError = rec.data.error ?? `Recall failed (${rec.status})`
        return
      }
      const hits = (rec.data.items ?? rec.data.results ?? []).filter((h) => h && h.text)
      if (!hits.length) {
        barError = 'No matching facts in your Memories yet. Save a note in Memories or connect an AI app.'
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
        barError = ga.data.error ?? 'Answer could not be cryptographically grounded to local Memories.'
        return
      }
      await verifyToken(ga.data.receiptToken, ga.data.verifyUrl ?? '')
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function verifyToken(tok: string, knownUrl = '') {
    const clean = tok.trim().replace(/^#/, '')
    const r = await fetch('/v1/verify', {
      method: 'POST',
      headers: { 'content-type': 'application/json', accept: 'application/json' },
      body: JSON.stringify({ token: clean })
    })
    const data = (await r.json().catch(() => ({}))) as VerifyReceiptPayload & { error?: string }
    if (!r.ok && data.error) {
      barError = data.error
      return
    }
    verifyResult = {
      data,
      token: clean,
      url: knownUrl || data.receipt?.verifyUrl || `/v1/verify/${encodeURIComponent(clean)}`
    }
  }
</script>

<div class="page">
  <!-- 1-Second Flash-Wow Centerpiece: Monumental Live Nektar Core Deck -->
  <section class="core-deck" class:pulsing={pulseFlash} aria-label="Live Nektar Core">
    <div class="deck-left">
      <div class="deck-status">
        <span class="sdot" class:off={!live}></span>
        <span>
          {s.network === 'main' ? 'BSV Mainnet' : s.network === 'testnet' ? 'BSV Testnet' : s.network}
          · {live ? 'Live' : 'Reconnecting'}
          {#if isDesktopCustody} · BSV Desktop custody{/if}
        </span>
      </div>

      {#if roleMode === 'operator'}
        <div class="hero-metric">
          <div class="big-num num">
            {#if isDesktopCustody}
              {s.treasury.basketItems ?? 0}
            {:else}
              {fmtSats(s.treasury.sats)}
            {/if}
          </div>
          <div class="big-unit">
            {#if isDesktopCustody}
              on-chain assets · {fmtSats(s.treasury.basketLockedSats ?? 0)} locked sats
            {:else}
              spendable sats
              {#if !s.treasury.funded}
                <span class="free-note">· Local Memories &amp; Receipts work free</span>
              {:else if s.receipts.earned > 0}
                <span class="earned num">· +{fmtSats(s.receipts.earned)} earned</span>
              {/if}
            {/if}
          </div>
        </div>
      {:else}
        <div class="hero-metric">
          <div class="big-num num">{s.receipts.count}</div>
          <div class="big-unit">
            verified receipts across <span class="hi num">{memoryCount}</span> {memoryCount === 1 ? 'Memory' : 'Memories'}
          </div>
        </div>
      {/if}

      {#if showSetupStrip}
        <div class="setup-strip" aria-label="Quick start progress">
          {#each setupSteps as st (st.id)}
            <button type="button" class="setup-step" class:done={st.done} onclick={() => onNavigate(st.tab)}>
              <span class="st-dot">{st.done ? '✓' : '○'}</span>
              <span>{st.label}</span>
            </button>
          {/each}
          <button type="button" class="setup-dismiss" onclick={() => (hideSetupStrip = true)} aria-label="Dismiss quick start">✕</button>
        </div>
      {/if}

      <div class="stat-strip">
        <button type="button" class="stat-cell" onclick={() => onNavigate('apps')}>
          <span class="stat-val num" class:ok={connectedApps.length > 0}>{connectedApps.length}</span>
          <span class="stat-lbl">AI apps docked</span>
        </button>
        <button type="button" class="stat-cell" onclick={() => onOpenMemoriesTab('memories')}>
          <span class="stat-val num">{anchoredCount}</span>
          <span class="stat-lbl">BSV anchored facts</span>
        </button>
        {#if roleMode === 'operator'}
          <button type="button" class="stat-cell" onclick={() => onNavigate('market')}>
            <span class="stat-val num">{activeListings}</span>
            <span class="stat-lbl">active listings</span>
          </button>
        {:else}
          <button type="button" class="stat-cell" onclick={() => onNavigate('memories')}>
            <span class="stat-val num">{s.memory?.records ?? 0}</span>
            <span class="stat-lbl">saved facts</span>
          </button>
        {/if}
      </div>

      {#if !isDesktopCustody && !s.treasury.funded && s.treasury.address}
        <div class="fund-strip">
          <span class="fund-lbl">Send {s.network === 'main' ? 'BSV' : 'Testnet BSV'} to</span>
          <code class="mono">{s.treasury.address}</code>
          <button type="button" class="fund-copy" onclick={copyFundAddr}>
            {copiedFundAddr ? 'Copied ✓' : 'Copy'}
          </button>
        </div>
      {/if}

      <div class="deck-actions">
        {#if connectedApps.length === 0 && detectedApps.length > 0}
          <button type="button" class="btn-pri" onclick={() => onNavigate('apps')}>
            Connect {detectedApps.length} detected AI {detectedApps.length === 1 ? 'app' : 'apps'}
          </button>
        {:else if !isDesktopCustody && !s.treasury.funded}
          <button type="button" class="btn-pri" onclick={() => onNavigate('wallet')}>
            Add BSV or connect BSV Desktop
          </button>
        {:else if roleMode === 'operator'}
          <button type="button" class="btn-pri" onclick={() => onNavigate('market')}>
            Open Market &amp; Boxes
          </button>
        {:else}
          <button type="button" class="btn-pri" onclick={() => onNavigate('memories')}>
            Open Memories
          </button>
        {/if}

        <button type="button" class="btn-ghost" onclick={() => onNavigate('commands')}>
          CLI commands
        </button>
        {#if roleMode === 'ai'}
          <button type="button" class="btn-ghost" onclick={() => onRoleModeChange('operator')}>
            Operator mode
          </button>
        {/if}
      </div>
    </div>

    <!-- Right: Reactive Living Nektar Core (logo.svg drop & orb + real signal paths) -->
    <div class="deck-visual" aria-label="Live node flow visualization">
      <svg viewBox="0 0 460 260" class="core-svg" role="img" aria-label="Connected AI apps flowing through Nektar Core to Memories and Receipts">
        <defs>
          <radialGradient id="honeyAura" cx="50%" cy="50%" r="50%">
            <stop offset="0%" stop-color="#f7991b" stop-opacity="0.28" />
            <stop offset="65%" stop-color="#f7991b" stop-opacity="0.06" />
            <stop offset="100%" stop-color="#221e1d" stop-opacity="0" />
          </radialGradient>
        </defs>

        <!-- Ambient warm honey glow behind logo core -->
        <circle cx="230" cy="126" r="88" fill="url(#honeyAura)" class="aura" />
        <circle cx="230" cy="126" r="56" fill="none" stroke="rgba(246,241,231,0.09)" stroke-width="1" />
        <circle cx="230" cy="126" r="72" fill="none" stroke="rgba(247,153,27,0.18)" stroke-width="1" stroke-dasharray="3 6" class="ring-spin" />

        <!-- Left conduits (AI Apps -> Core) -->
        {#each visualApps as app, i}
          {@const y = visualApps.length === 1 ? 126 : visualApps.length === 2 ? (i === 0 ? 84 : 168) : (58 + i * 68)}
          <path
            d="M 124 {y} C 158 {y}, 168 126, 194 126"
            fill="none"
            stroke={app.active ? 'rgba(247,153,27,0.45)' : 'rgba(246,241,231,0.14)'}
            stroke-width="1.5"
            class="conduit"
            class:lit={pulseFlash && app.active}
          />
          <g class="svg-node" role="button" tabindex="0" onclick={() => onNavigate('apps')} onkeydown={(e) => e.key === 'Enter' && onNavigate('apps')}>
            <rect x="8" y={y - 16} width="116" height="32" rx="8" fill="#161312" stroke={app.active ? 'rgba(247,153,27,0.42)' : 'rgba(246,241,231,0.14)'} />
            <circle cx="22" cy={y} r="3.5" fill={app.active ? '#4ade80' : '#a3998d'} />
            <text x="32" y={y + 4} fill="#f6f1e7" font-size="11.5" font-weight="500">{firstLine(app.label, 14)}</text>
          </g>
        {/each}

        <!-- Right conduits (Core -> Memories / Receipts / Market) -->
        <path d="M 266 126 C 296 126, 306 72, 336 72" fill="none" stroke="rgba(246,241,231,0.22)" stroke-width="1.5" class="conduit" class:lit={pulseFlash} />
        <path d="M 266 126 C 296 126, 306 126, 336 126" fill="none" stroke={receiptCount > 0 ? 'rgba(74,222,128,0.45)' : 'rgba(246,241,231,0.16)'} stroke-width="1.5" class="conduit" class:lit={pulseFlash} />
        <path d="M 266 126 C 296 126, 306 180, 336 180" fill="none" stroke={roleMode === 'operator' ? 'rgba(247,153,27,0.42)' : 'rgba(246,241,231,0.14)'} stroke-width="1.5" class="conduit" class:lit={pulseFlash} />

        <!-- Right output nodes -->
        <g class="svg-node" role="button" tabindex="0" onclick={() => onOpenMemoriesTab('memories')} onkeydown={(e) => e.key === 'Enter' && onOpenMemoriesTab('memories')}>
          <rect x="336" y="56" width="116" height="32" rx="8" fill="#161312" stroke="rgba(246,241,231,0.15)" />
          <text x="348" y="76" fill="#f6f1e7" font-size="11.5" font-weight="600">Memories</text>
          <text x="440" y="76" fill="#a3998d" font-size="11" text-anchor="end">{memoryCount}</text>
        </g>

        <g class="svg-node" role="button" tabindex="0" onclick={() => onOpenMemoriesTab('receipts')} onkeydown={(e) => e.key === 'Enter' && onOpenMemoriesTab('receipts')}>
          <rect x="336" y="110" width="116" height="32" rx="8" fill="#161312" stroke={receiptCount > 0 ? 'rgba(74,222,128,0.38)' : 'rgba(246,241,231,0.14)'} />
          <circle cx="348" cy="126" r="3.5" fill={receiptCount > 0 ? '#4ade80' : '#7e756b'} />
          <text x="358" y="130" fill="#f6f1e7" font-size="11.5" font-weight="600">Receipts</text>
          <text x="440" y="130" fill="#4ade80" font-size="11" text-anchor="end">{receiptCount}</text>
        </g>

        <g
          class="svg-node"
          role="button"
          tabindex="0"
          onclick={() => (roleMode === 'operator' ? onNavigate('market') : onNavigate('commands'))}
          onkeydown={(e) => e.key === 'Enter' && (roleMode === 'operator' ? onNavigate('market') : onNavigate('commands'))}
        >
          <rect x="336" y="164" width="116" height="32" rx="8" fill="#161312" stroke={roleMode === 'operator' ? 'rgba(247,153,27,0.38)' : 'rgba(246,241,231,0.14)'} />
          <text x="348" y="184" fill="#f6f1e7" font-size="11.5" font-weight="600">{roleMode === 'operator' ? 'Market' : 'Commands'}</text>
          <text x="440" y="184" fill="#f7991b" font-size="11" text-anchor="end">{roleMode === 'operator' ? dealList.length : '50+'}</text>
        </g>

        <!-- Sculptural logo.svg Nektar Core Centerpiece -->
        <g transform="translate(194, 90)">
          <rect width="72" height="72" rx="18" fill="#221e1d" stroke="rgba(247,153,27,0.45)" stroke-width="1.4" />
          <svg viewBox="0 0 400 400" x="6" y="6" width="60" height="60">
            <path
              fill="#f7991b"
              d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"
            />
            <circle class="core-orb" cx="307" cy="78" r="38" fill="#f7991b" />
            <ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d" />
            <ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d" />
            <path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round" />
          </svg>
        </g>

        <!-- Real-event status caption -->
        <text x="230" y="236" text-anchor="middle" fill={pulseFlash ? '#f7991b' : '#a3998d'} font-size="12">
          {lastEventLabel}
        </text>
      </svg>
    </div>
  </section>

  <!-- Immediate Ask or Verify Bar (zero modal detour) -->
  <section class="quick-bar" aria-label="Ask Memories or verify a receipt">
    <form class="ask-form" onsubmit={runQuickAsk}>
      <input
        type="text"
        class="main-in"
        bind:value={query}
        placeholder="Ask your Memories (issues a Receipt) or paste a receipt token…"
        disabled={busy}
      />
      <button type="submit" class="btn-pri" disabled={busy || !query.trim()}>
        {busy ? 'Checking…' : query.trim().startsWith('nektar') ? 'Verify' : 'Ask'}
      </button>
    </form>
    {#if barError}<p class="bar-err">{barError}</p>{/if}
    {#if verifyResult}
      <ReceiptXRay
        data={verifyResult.data}
        token={verifyResult.token}
        verifyUrl={verifyResult.url}
        onOpenSource={(shard, path) => onOpenRepo(shard, path, 'files')}
        {onToast}
      />
    {/if}
  </section>

  <!-- Live Two-Column Activity Deck -->
  <section class="feed-grid">
    <div class="panel">
      <div class="phead">
        <h2>Memories &amp; Receipts</h2>
        <button type="button" class="link-btn" onclick={() => onOpenMemoriesTab('memories')}>View all →</button>
      </div>
      {#if receiptList.length === 0 && recentRepos.length === 0}
        <div class="empty">No Memories or Receipts yet. Save a note or dock an AI app to start building provable context.</div>
      {:else}
        {#if receiptList.length > 0}
          <div class="subbar">
            <span>Latest Receipts <span class="subbar-hint">· Cited AI answers</span></span>
            <button type="button" class="subbar-link" onclick={() => onOpenMemoriesTab('receipts')}>All Receipts →</button>
          </div>
          <div class="rows">
            {#each receiptList.slice(0, 3) as r (r.url || `${r.seq}-${r.at}`)}
              <button type="button" class="row" onclick={() => onInspectReceipt(r)}>
                <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                <span class="rcol">
                  <span class="rtxt">{firstLine(r.answer || `Verified answer (${r.shards.map(prettyMemoryName).join(', ')})`, 74)}</span>
                  {#if r.shards.length > 0}
                    <span class="rfrom">from {r.shards.map(prettyMemoryName).join(', ')}</span>
                  {/if}
                </span>
                <span class="rmeta">{r.at ? agoMs(r.at) : 'Receipt'}</span>
              </button>
            {/each}
          </div>
        {/if}

        {#if recentRepos.length > 0}
          <div class="subbar">
            <span>Active Memories <span class="subbar-hint">· Source notebooks</span></span>
            <button type="button" class="subbar-link" onclick={() => onOpenMemoriesTab('memories')}>All Memories →</button>
          </div>
          <div class="rows">
            {#each recentRepos.slice(0, 3) as repo (repo.repo)}
              {@const rcpCnt = Math.max(repo.receiptCount ?? 0, localReceiptCountByShard.get(repo.repo) ?? 0)}
              <button type="button" class="row" onclick={() => onOpenRepo(repo.repo, undefined, 'files')}>
                <span class="rdot mem"></span>
                <span class="rtxt">
                  {prettyMemoryName(repo.repo)}
                  <span class="mut">· {repo.commitCount} rev</span>
                  {#if repo.anchorCount > 0}<span class="ok-txt"> · Anchored ✓</span>{/if}
                  {#if rcpCnt > 0}<span class="amber-txt num"> · {rcpCnt} {rcpCnt === 1 ? 'receipt' : 'receipts'}</span>{/if}
                </span>
                <span class="rmeta">{repo.updatedAt ? agoUnix(repo.updatedAt) : ''}</span>
              </button>
            {/each}
          </div>
        {/if}
      {/if}
    </div>

    <div class="panel">
      {#if roleMode === 'operator'}
        <div class="phead">
          <h2>Recent Market Deals</h2>
          <button type="button" class="link-btn" onclick={() => onNavigate('market')}>Open Market →</button>
        </div>
        {#if dealList.length === 0}
          <div class="empty">
            No settled deals yet. List a scrubbed Capsule or publish a WASM Box to start earning sats autonomously.
          </div>
        {:else}
          <div class="rows">
            {#each dealList as d (d.op)}
              <button type="button" class="row" onclick={() => onInspectDeal(d)}>
                <span class="rdot" class:ok={d.role === 'seller'}></span>
                <span class="rtxt">
                  {d.role === 'seller' ? 'Sold' : 'Bought'} {prettyMemoryName(d.shard || d.cause || 'Capsule')}
                </span>
                <span class="rmeta num" class:ok={d.role === 'seller'}>
                  {#if d.priceSats}{d.role === 'seller' ? '+' : '-'}{fmtCompactSats(d.priceSats)} sats{/if}
                </span>
              </button>
            {/each}
          </div>
        {/if}
      {:else}
        <div class="phead">
          <h2>Connected AI Apps</h2>
          <button type="button" class="link-btn" onclick={() => onNavigate('apps')}>Manage →</button>
        </div>
        {#if connectedApps.length === 0}
          <div class="empty">
            No AI apps connected yet. Open <strong>AI apps</strong> to wire Claude, Cursor, Codex, or Hermes in one click.
          </div>
        {:else}
          <div class="rows">
            {#each connectedApps.slice(0, 5) as app (app.id)}
              <button type="button" class="row" onclick={() => onNavigate('apps')}>
                <span class="rdot ok"></span>
                <span class="rtxt">{app.label}</span>
                <span class="rmeta">{app.tierLabel}</span>
              </button>
            {/each}
          </div>
        {/if}
      {/if}
    </div>
  </section>
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 1080px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.25rem;
  }

  /* 1-Second Monumental Core Deck */
  .core-deck {
    display: grid;
    grid-template-columns: minmax(0, 1.12fr) minmax(300px, 0.95fr);
    gap: 1.5rem;
    align-items: center;
    padding: 1.65rem 1.8rem;
    background:
      radial-gradient(65% 90% at 78% 50%, rgb(247 153 27 / 9%) 0%, rgb(34 30 29 / 0%) 72%),
      var(--surf);
    border: 1px solid var(--line2);
    border-radius: 16px;
    transition: border-color 240ms var(--ease);
  }
  .core-deck.pulsing {
    border-color: var(--amber);
  }
  .deck-left {
    display: flex;
    flex-direction: column;
    gap: 1.05rem;
    min-width: 0;
  }
  .deck-status {
    display: inline-flex;
    align-items: center;
    gap: 0.45rem;
    font-size: var(--text-sm);
    font-weight: 500;
    color: var(--mut);
  }
  .sdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--ok);
  }
  .sdot.off {
    background: var(--bad);
  }
  .hero-metric {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .big-num {
    font-size: clamp(2.5rem, 4.8vw, 3.85rem);
    font-weight: 700;
    letter-spacing: -0.045em;
    line-height: 0.98;
    color: var(--ink);
  }
  .big-unit {
    font-size: var(--text-body);
    color: var(--mut);
  }
  .earned {
    color: var(--ok);
    font-weight: 600;
  }
  .free-note {
    color: var(--ok);
    font-weight: 500;
  }
  .hi {
    color: var(--ink);
    font-weight: 600;
  }

  .stat-strip {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    border-top: 1px solid var(--line);
    border-bottom: 1px solid var(--line);
    padding: 0.75rem 0;
    gap: 0.75rem;
  }
  .stat-cell {
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    display: flex;
    flex-direction: column;
    gap: 2px;
    cursor: pointer;
  }
  .stat-val {
    font-size: 18px;
    font-weight: 700;
    letter-spacing: -0.02em;
    color: var(--ink);
  }
  .stat-val.ok {
    color: var(--ok);
  }
  .stat-lbl {
    font-size: 12.5px;
    color: var(--mut);
  }
  .stat-cell:hover .stat-lbl {
    color: var(--amber);
  }

  .deck-actions {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    flex-wrap: wrap;
  }
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: 8px;
    padding: 0.52rem 1.05rem;
    font-size: var(--text-body);
    font-weight: 600;
    cursor: pointer;
    transition: background-color 140ms var(--ease);
  }
  .btn-pri:hover:not(:disabled) {
    background: var(--amber-hi);
  }
  .btn-pri:disabled {
    opacity: 0.45;
    cursor: default;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.48rem 0.85rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .btn-ghost:hover {
    border-color: var(--amber);
    color: var(--ink);
  }

  /* Living Nektar Core SVG */
  .deck-visual {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 12px;
    padding: 0.5rem;
    overflow: hidden;
  }
  .core-svg {
    width: 100%;
    height: auto;
    display: block;
  }
  .svg-node {
    cursor: pointer;
  }
  .svg-node:hover rect {
    stroke: var(--amber);
  }
  .conduit {
    transition: stroke 240ms var(--ease), stroke-width 240ms var(--ease);
  }
  .conduit.lit {
    stroke: var(--amber);
    stroke-width: 2.2;
  }
  .core-orb {
    transform-origin: 307px 78px;
    animation: orbBreath 5.5s var(--ease) infinite;
  }
  .ring-spin {
    transform-origin: 230px 126px;
    animation: slowOrbit 36s linear infinite;
  }
  @keyframes orbBreath {
    0%,
    100% {
      transform: translate(0, 0);
    }
    50% {
      transform: translate(-3px, -5px);
    }
  }
  @keyframes slowOrbit {
    from {
      transform: rotate(0deg);
    }
    to {
      transform: rotate(360deg);
    }
  }

  /* Quick Ask / Verify Bar */
  .quick-bar {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    padding: 0.9rem 1rem;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .ask-form {
    display: flex;
    gap: 0.55rem;
  }
  .main-in {
    flex: 1;
    min-width: 0;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.6rem 0.85rem;
    font-size: var(--text-body);
  }
  .main-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .bar-err {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--bad);
  }

  /* Live Feed Grid */
  .feed-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 1.15rem;
  }
  .panel {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    overflow: hidden;
    display: flex;
    flex-direction: column;
  }
  .phead {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0.85rem 1.1rem;
    border-bottom: 1px solid var(--line);
  }
  h2 {
    margin: 0;
    font-size: 14.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
  }
  .link-btn:hover {
    text-decoration: underline;
  }
  .rows {
    display: flex;
    flex-direction: column;
  }
  .row {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    padding: 0.72rem 1.1rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: transparent;
    color: var(--ink);
    text-align: left;
    cursor: pointer;
    font-size: var(--text-sm);
    transition: background-color 140ms var(--ease);
  }
  .row:last-child {
    border-bottom: 0;
  }
  .row:hover {
    background: var(--surf2);
  }
  .rdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .rdot.ok {
    background: var(--ok);
  }
  .rdot.bad {
    background: var(--bad);
  }
  .rdot.mem {
    background: var(--mut2);
    border-radius: 2px;
  }
  .subbar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.45rem 1.1rem;
    background: var(--bg);
    border-bottom: 1px solid var(--line);
    font-size: 11.5px;
    font-weight: 600;
    color: var(--ink2);
  }
  .subbar-hint {
    font-weight: 400;
    color: var(--mut2);
  }
  .subbar-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 11.5px;
    font-weight: 500;
    cursor: pointer;
  }
  .subbar-link:hover {
    color: var(--amber);
  }
  .rcol {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.1rem;
  }
  .rfrom {
    font-size: 11.5px;
    color: var(--amber);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .ok-txt { color: var(--ok); }
  .amber-txt { color: var(--amber); }
  .rtxt {
    flex: 1;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .rmeta {
    color: var(--mut2);
    font-size: 12px;
    flex-shrink: 0;
  }
  .rmeta.ok {
    color: var(--ok);
    font-weight: 600;
  }
  .mut {
    color: var(--mut);
  }
  .empty {
    padding: 1.5rem 1.1rem;
    color: var(--mut);
    font-size: var(--text-sm);
    line-height: 1.55;
  }
  .fund-strip {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.48rem 0.72rem;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 9px;
    min-width: 0;
  }
  .fund-lbl {
    font-size: 12px;
    color: var(--mut);
    white-space: nowrap;
  }
  .fund-strip code {
    flex: 1;
    min-width: 0;
    font-size: 12.5px;
    color: var(--amber);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .fund-copy {
    flex-shrink: 0;
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink2);
    font: inherit;
    font-size: 12px;
    padding: 0.2rem 0.55rem;
    cursor: pointer;
  }
  .fund-copy:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .setup-strip {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
    padding: 0.42rem 0.55rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 9px;
  }
  .setup-step {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 999px;
    padding: 0.22rem 0.62rem;
    color: var(--ink2);
    font: inherit;
    font-size: 12px;
    cursor: pointer;
  }
  .setup-step:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .setup-step.done {
    border-color: rgba(74, 222, 128, 0.38);
    color: var(--ok);
  }
  .st-dot {
    font-size: 11px;
    font-weight: 700;
  }
  .setup-dismiss {
    margin-left: auto;
    background: transparent;
    border: 0;
    color: var(--mut2);
    font-size: 12px;
    cursor: pointer;
    padding: 0.15rem 0.35rem;
  }
  .setup-dismiss:hover {
    color: var(--ink);
  }

  @media (max-width: 920px) {
    .core-deck,
    .feed-grid {
      grid-template-columns: 1fr;
    }
    .page {
      padding: 1.1rem 1rem 2rem;
    }
  }
</style>
