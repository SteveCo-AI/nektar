<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    DealFeedEntry,
    DockClient,
    DrawerTarget,
    FeedFragment,
    MarketTapeEvent,
    MemoryDrawerTab,
    NavTab,
    PeerInfo,
    PulseSignal,
    Receipt,
    State
  } from './lib/types'
  import { fmtSats, prettyMemoryName } from './lib/format'
  import { operatorFetch, registerOperatorPrompter, switchNetworkProfile } from './lib/api'
  import './lib/appTheme.css'
  import {
    buildAppCommands,
    createAppEventSource,
    decideApprovalAction,
    forgetMemoryAction
  } from './lib/appActions'
  import AuthGate from './components/AuthGate.svelte'
  import Sidebar from './components/Sidebar.svelte'
  import MemoriesView from './components/MemoriesView.svelte'
  import DockView from './components/DockView.svelte'
  import MarketView from './components/MarketView.svelte'
  import WalletView from './components/WalletView.svelte'
  import SettingsView from './components/SettingsView.svelte'
  import AppOverlays from './components/AppOverlays.svelte'

  let s = $state<State | null>(null)
  let dockedApps = $state<DockClient[]>([])
  let needsAuth = $state(false)
  let live = $state(false)
  let tab = $state<NavTab>('memories')
  let settingsSub = $state<'general' | 'embeddings' | 'hubs'>('general')
  let marketModeReq = $state<{ mode: 'buy' | 'sell' | 'box'; domain?: string; sats?: number; seq: number } | null>(null)
  let marketModeSeq = 0
  let walletSheetReq = $state<{ sheet: 'receive'; seq: number } | null>(null)
  let walletSheetSeq = 0
  let hashVerifyToken = $state<string>('')
  let drawer = $state<DrawerTarget>(null)
  let drawerHistory = $state<DrawerTarget[]>([])
  let paletteOpen = $state(false)
  let incomingCapsule = $state<File | null>(null)
  let incomingReceiptFile = $state<File | null>(null)
  let incomingFiles = $state<File[]>([])
  let dragDepth = $state(0)
  let memoriesTabRequest = $state<{ listTab: 'memories' | 'receipts'; seq: number } | null>(null)
  let memoriesTabSeq = 0
  let toast = $state<{ msg: string; isErr: boolean } | null>(null)
  let toastTimer: ReturnType<typeof setTimeout> | null = null

  // Mobile network switchboard popover state
  let mobSwitchOpen = $state(false)
  let mobConfirmMain = $state(false)
  let mobSwitchBusy = $state(false)
  let mobSwitchMsg = $state('')

  let pulse = $state<PulseSignal | null>(null)
  let pulseSeq = 0
  let loadDebounce: ReturnType<typeof setTimeout> | null = null

  function emitPulse(event: string, tape?: MarketTapeEvent) {
    pulseSeq += 1
    pulse = { seq: pulseSeq, event, ts: Date.now(), tape }
  }

  let modalMode = $state<'none' | 'token' | 'confirm'>('none')
  let modalTitle = $state('')
  let modalDetail = $state('')
  let tokenResolver: ((v: string | null) => void) | null = null
  let confirmResolver: ((ok: boolean) => void) | null = null

  function showToast(msg: string, isErr = false) {
    toast = { msg, isErr }
    if (toastTimer) clearTimeout(toastTimer)
    toastTimer = setTimeout(() => (toast = null), 3400)
  }

  function promptOperator(reason: string): Promise<string | null> {
    modalTitle = 'Operator authorization'
    modalDetail = reason
    modalMode = 'token'
    return new Promise((resolve) => {
      tokenResolver = resolve
    })
  }

  function askConfirm(title: string, detail: string): Promise<boolean> {
    modalTitle = title
    modalDetail = detail
    modalMode = 'confirm'
    return new Promise((resolve) => {
      confirmResolver = resolve
    })
  }

  function selectTab(next: NavTab) {
    tab = next
    mobSwitchOpen = false
  }

  function navigateDrawer(next: DrawerTarget, pushHistory = false) {
    if (!next) {
      drawer = null
      drawerHistory = []
      return
    }
    if (pushHistory && drawer) {
      drawerHistory = [...drawerHistory, drawer]
    } else if (!pushHistory) {
      drawerHistory = []
    }
    drawer = next
  }

  function backDrawer() {
    if (drawerHistory.length === 0) return
    const prev = drawerHistory[drawerHistory.length - 1]
    drawerHistory = drawerHistory.slice(0, -1)
    drawer = prev
  }

  function labelForTarget(t: DrawerTarget): string {
    if (!t) return ''
    if (t.kind === 'repo') return prettyMemoryName(t.repo)
    if (t.kind === 'receipt') return 'Receipt'
    if (t.kind === 'memory') return prettyMemoryName(t.item.shard)
    if (t.kind === 'deal') return 'Deal'
    return t.item.handle || 'Peer'
  }

  async function loadDock() {
    try {
      const r = await fetch('/v1/dock/detect')
      if (r.ok) {
        const j = (await r.json()) as { clients?: DockClient[] }
        dockedApps = j.clients ?? []
      }
    } catch {}
  }

  async function load() {
    try {
      const r = await fetch('/state')
      if (r.status === 401) {
        needsAuth = true
        return
      }
      if (!r.ok) throw new Error(`state ${r.status}`)
      needsAuth = false
      s = await r.json()
      document.title = s && s.treasury.sats > 0 ? `${fmtSats(s.treasury.sats)} sats · nektar` : 'nektar · Provable AI Memory'
    } catch (e) {
      showToast(String(e), true)
    }
  }

  function scheduleLoad() {
    if (loadDebounce) clearTimeout(loadDebounce)
    loadDebounce = setTimeout(() => {
      loadDebounce = null
      void load()
    }, 180)
  }

  const actionDeps = { showToast, askConfirm, load }

  function focusMarket(mode: 'buy' | 'sell' | 'box', domain?: string, sats?: number) {
    drawer = null
    drawerHistory = []
    selectTab('market')
    marketModeSeq += 1
    marketModeReq = { mode, domain, sats, seq: marketModeSeq }
  }

  function openWalletReceive() {
    drawer = null
    drawerHistory = []
    selectTab('wallet')
    walletSheetSeq += 1
    walletSheetReq = { sheet: 'receive', seq: walletSheetSeq }
  }

  function openMemoryRepo(repoName: string, path?: string, drawerTab?: MemoryDrawerTab) {
    navigateDrawer({ kind: 'repo', repo: repoName, path, tab: drawerTab }, Boolean(drawer))
  }

  function openMemoriesTab(listTab: 'memories' | 'receipts') {
    drawer = null
    drawerHistory = []
    selectTab('memories')
    memoriesTabSeq += 1
    memoriesTabRequest = { listTab, seq: memoriesTabSeq }
  }

  function readHashToken() {
    const raw = decodeURIComponent((window.location.hash || '').replace(/^#/, '').trim())
    if (raw.startsWith('nektarr1.') || raw.startsWith('nektarx1.')) {
      hashVerifyToken = raw
      tab = 'memories'
    }
  }

  async function resumeSpendGuard() {
    if (s?.autonomy?.killSwitch) {
      const r = await operatorFetch('POST', '/v1/automation/kill', { enabled: false }, 'Resume autonomous trading')
      if (r && r.ok) {
        showToast('Trading resumed')
        await load()
      }
      return
    }
    if (s?.autonomy?.watchdog?.spendPaused) {
      const r = await operatorFetch('POST', '/v1/autonomy/reset', {}, 'Reset safety watchdog')
      if (r && r.ok) {
        showToast('Safety watchdog reset')
        await load()
      }
    }
  }

  async function doMobSwitchNetwork(target: 'main' | 'test') {
    if (target === 'main' && !mobConfirmMain) {
      mobSwitchMsg = 'Check I_UNDERSTAND first'
      return
    }
    mobSwitchBusy = true
    mobSwitchMsg = ''
    const res = await switchNetworkProfile(target, target === 'main' ? 'I_UNDERSTAND' : undefined)
    mobSwitchBusy = false
    if (!res || !res.ok) {
      mobSwitchMsg = res?.data?.error ?? 'Switch cancelled'
      return
    }
    if (res.data.daemonLive && res.data.url) {
      window.location.href = res.data.url
      return
    }
    mobSwitchMsg = `Switched profile to ${res.data.network.toUpperCase()} (:${res.data.port}).`
  }

  function handleDragEnter(e: DragEvent) {
    if (e.dataTransfer?.types?.includes('Files')) {
      e.preventDefault()
      dragDepth += 1
    }
  }
  function handleDragOver(e: DragEvent) {
    if (e.dataTransfer?.types?.includes('Files')) e.preventDefault()
  }
  function handleDragLeave(e: DragEvent) {
    if (e.dataTransfer?.types?.includes('Files')) {
      e.preventDefault()
      dragDepth = Math.max(0, dragDepth - 1)
    }
  }
  function handleDrop(e: DragEvent) {
    dragDepth = 0
    const list = Array.from(e.dataTransfer?.files ?? [])
    if (list.length === 0) return
    e.preventDefault()
    tab = 'memories'
    const rcp = list.find((f) => {
      const low = f.name.toLowerCase()
      return low.endsWith('.receipt.json') || (low.includes('receipt') && low.endsWith('.json'))
    })
    if (rcp) {
      incomingReceiptFile = rcp
      return
    }
    const nkt = list.find((f) => f.name.toLowerCase().endsWith('.nkt'))
    if (nkt) incomingCapsule = nkt
    else incomingFiles = list
  }

  const commands = $derived(
    buildAppCommands({
      s,
      focusMarket: (m) => focusMarket(m),
      setTab: selectTab,
      openMemoriesTab,
      openWalletReceive,
      openSettingsSection: (sub) => {
        settingsSub = sub
        selectTab('settings')
      },
      openMemoryRepo: (repo) => openMemoryRepo(repo, undefined, 'files')
    })
  )

  let es: EventSource | null = null
  function connectEvents() {
    es?.close()
    es = createAppEventSource({
      onLiveChange: (v) => (live = v),
      onPulse: emitPulse,
      onScheduleLoad: scheduleLoad,
      onDockEvent: () => void loadDock()
    })
  }

  const liveDrawer = $derived.by<DrawerTarget>(() => {
    const cur = drawer
    if (!cur || !s) return cur
    if (cur.kind === 'memory') {
      const fresh = (s.feed ?? []).find((f) => f.shard === cur.item.shard && f.seq === cur.item.seq)
      return fresh ? { kind: 'memory', item: fresh } : cur
    }
    if (cur.kind === 'receipt') {
      const fresh = (s.receipts?.list ?? []).find((r) => r.url === cur.item.url || (r.seq === cur.item.seq && r.at === cur.item.at))
      return fresh ? { kind: 'receipt', item: fresh } : cur
    }
    if (cur.kind === 'deal') {
      const fresh = (s.automation?.deals ?? []).find((d) => d.op === cur.item.op)
      return fresh ? { kind: 'deal', item: fresh } : cur
    }
    if (cur.kind === 'peer') {
      const fresh = (s.net?.peers ?? []).find((p) => p.pub === cur.item.pub)
      return fresh ? { kind: 'peer', item: fresh } : cur
    }
    return cur
  })

  const dockedCount = $derived(dockedApps.filter((c) => c.docked).length)
  const detectedUndocked = $derived(dockedApps.filter((c) => c.detected && !c.docked).length)
  const marketEnabled = $derived(Boolean(s?.marketEnabled))
  const pendingApprovals = $derived(s?.automation?.pending ?? [])
  const killSwitchOn = $derived(Boolean(s?.autonomy?.killSwitch))
  const watchdogPaused = $derived(Boolean(s?.autonomy?.watchdog?.spendPaused))
  const memoryCount = $derived(Math.max(s?.repos?.length ?? 0, s?.memory?.shards ?? 0))
  const isDesktopCustody = $derived((s?.treasury?.walletMode ?? 'embedded') === 'client')
  const isMain = $derived(s?.network === 'main' || s?.network === 'mainnet')
  const mobNetLabel = $derived(isMain ? 'MAIN' : s?.network === 'testnet' ? 'TEST' : (s?.network ?? 'NET').toUpperCase())
  const backLabel = $derived(drawerHistory.length > 0 ? labelForTarget(drawerHistory[drawerHistory.length - 1]) : '')

  function onGlobalKey(e: KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault()
      paletteOpen = !paletteOpen
    }
  }

  onMount(() => {
    registerOperatorPrompter(promptOperator)
    readHashToken()
    window.addEventListener('hashchange', readHashToken)
    const onVisibility = () => {
      if (document.visibilityState === 'visible' && !needsAuth) {
        scheduleLoad()
        void loadDock()
      }
    }
    document.addEventListener('visibilitychange', onVisibility)
    void (async () => {
      await load()
      if (!needsAuth) {
        connectEvents()
        void loadDock()
      }
    })()
    return () => {
      window.removeEventListener('hashchange', readHashToken)
      document.removeEventListener('visibilitychange', onVisibility)
      es?.close()
      if (loadDebounce) clearTimeout(loadDebounce)
    }
  })
</script>

<svelte:window
  onkeydown={onGlobalKey}
  ondragenter={handleDragEnter}
  ondragover={handleDragOver}
  ondragleave={handleDragLeave}
  ondrop={handleDrop}
/>

{#if needsAuth}
  <AuthGate
    onUnlocked={() => {
      needsAuth = false
      void load()
      void loadDock()
      connectEvents()
    }}
  />
{:else if !s}
  <div class="boot">Starting nektar…</div>
{:else}
  <div class="shell">
    <Sidebar
      {tab}
      {live}
      network={s.network}
      {marketEnabled}
      sats={s.treasury.sats}
      {isDesktopCustody}
      {memoryCount}
      {dockedCount}
      {detectedUndocked}
      pendingApprovals={pendingApprovals.length}
      connectedHubs={s.net.hosts?.length ?? 0}
      onSelect={selectTab}
      onOpenPalette={() => (paletteOpen = true)}
    />

    <main class="center">
      <!-- Compact Mobile Top Header -->
      <header class="mob-bar" aria-label="Mobile navigation header">
        <button type="button" class="mob-brand" onclick={() => selectTab('memories')}>
          <svg viewBox="0 0 400 400" width="22" height="22" aria-hidden="true">
            <rect width="400" height="400" fill="#221e1d" rx="88" />
            <path fill="#f7991b" d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z" />
            <circle cx="307" cy="78" r="38" fill="#f7991b" />
            <ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d" />
            <ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d" />
            <path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round" />
          </svg>
          <span>nektar</span>
        </button>
        <div class="mob-right">
          <button
            type="button"
            class="mob-net"
            class:emerald={isMain}
            class:amber={!isMain}
            onclick={() => (mobSwitchOpen = !mobSwitchOpen)}
            aria-label="Switch network"
          >
            <span class="dot" class:off={!live}></span>
            <span>{mobNetLabel}</span>
          </button>
          <button
            type="button"
            class="mob-ico"
            class:on={tab === 'settings'}
            onclick={() => selectTab('settings')}
            aria-label="Settings"
          >
            ⚙
          </button>
          <button type="button" class="mob-jump" onclick={() => (paletteOpen = true)} aria-label="Quick jump">⌘K</button>
        </div>
      </header>

      {#if mobSwitchOpen}
        <div class="mob-net-drawer">
          <div class="mnd-head">
            <strong>Network Switchboard</strong>
            <button type="button" class="mnd-x" onclick={() => (mobSwitchOpen = false)}>✕</button>
          </div>
          {#if isMain}
            <button type="button" class="mnd-btn amber" disabled={mobSwitchBusy} onclick={() => doMobSwitchNetwork('test')}>
              Switch to Testnet (:18430)
            </button>
          {:else}
            <label class="mnd-chk">
              <input type="checkbox" bind:checked={mobConfirmMain} />
              <span>I_UNDERSTAND (real BSV)</span>
            </label>
            <button type="button" class="mnd-btn emerald" disabled={mobSwitchBusy} onclick={() => doMobSwitchNetwork('main')}>
              Switch to Mainnet (:18420)
            </button>
          {/if}
          {#if mobSwitchMsg}<div class="mnd-msg">{mobSwitchMsg}</div>{/if}
        </div>
      {/if}

      {#if (marketEnabled && killSwitchOn) || watchdogPaused}
        <div class="global-alert bad" role="alert">
          <span>
            <strong>{marketEnabled && killSwitchOn ? 'Trading paused' : 'Safety pause active'}:</strong>
            {marketEnabled && killSwitchOn ? 'Autonomous buying and selling are turned off.' : (s.autonomy?.watchdog?.pausedReason || 'Safety breaker tripped.')}
          </span>
          <button type="button" class="alert-btn bad" onclick={() => void resumeSpendGuard()}>
            {marketEnabled && killSwitchOn ? 'Resume' : 'Reset'}
          </button>
        </div>
      {/if}

      {#if marketEnabled && pendingApprovals.length > 0}
        <div class="global-alert amber" role="status">
          <div class="ap-info">
            <strong>Approval needed:</strong>
            <span>{pendingApprovals[0].reason || 'Pending trade request'}</span>
            {#if pendingApprovals[0].maxExtraSats > 0}
              <span class="num">({fmtSats(pendingApprovals[0].maxExtraSats)} sats)</span>
            {/if}
            {#if pendingApprovals.length > 1}
              <span class="mut">+{pendingApprovals.length - 1} more</span>
            {/if}
          </div>
          <div class="ap-acts">
            <button type="button" class="alert-btn amber" onclick={() => void decideApprovalAction(pendingApprovals[0].id, true, actionDeps)}>Approve</button>
            <button type="button" class="alert-btn ghost" onclick={() => void decideApprovalAction(pendingApprovals[0].id, false, actionDeps)}>Deny</button>
          </div>
        </div>
      {/if}

      {#if tab === 'memories'}
        <MemoriesView
          {s}
          {live}
          {pulse}
          {marketEnabled}
          {dockedApps}
          initialVerifyToken={hashVerifyToken}
          {memoriesTabRequest}
          {incomingFiles}
          {incomingCapsule}
          {incomingReceiptFile}
          onClearVerifyToken={() => (hashVerifyToken = '')}
          onClearIncoming={() => {
            incomingFiles = []
            incomingCapsule = null
            incomingReceiptFile = null
          }}
          onNavigate={selectTab}
          onOpenRepo={openMemoryRepo}
          onSellMemory={(repo) => focusMarket('sell', repo)}
          onInspectMemory={(m: FeedFragment) => navigateDrawer({ kind: 'memory', item: m })}
          onInspectReceipt={(r: Receipt) => navigateDrawer({ kind: 'receipt', item: r })}
          onRefresh={load}
          onToast={showToast}
        />
      {:else if tab === 'apps'}
        <DockView onDockChanged={() => void loadDock()} onToast={showToast} />
      {:else if tab === 'market' && marketEnabled}
        <MarketView
          {s}
          {pulse}
          modeRequest={marketModeReq}
          onInspectDeal={(d: DealFeedEntry) => navigateDrawer({ kind: 'deal', item: d })}
          onInspectPeer={(p: PeerInfo) => navigateDrawer({ kind: 'peer', item: p })}
          onOpenRepo={(repo, path) => openMemoryRepo(repo, path, 'files')}
          onRefresh={load}
          onToast={showToast}
        />
      {:else if tab === 'wallet'}
        <WalletView
          {s}
          {pulse}
          openSheetRequest={walletSheetReq}
          onRefresh={load}
          onToast={showToast}
          onConfirm={askConfirm}
        />
      {:else}
        <SettingsView
          {s}
          {live}
          {pulse}
          bind:sub={settingsSub}
          onRefresh={load}
          onToast={showToast}
        />
      {/if}
    </main>
  </div>

  <AppOverlays
    {dragDepth}
    {marketEnabled}
    drawer={liveDrawer}
    fallbackReceipts={s.receipts?.list ?? []}
    {pulse}
    canBack={drawerHistory.length > 0}
    {backLabel}
    {paletteOpen}
    {commands}
    {modalMode}
    {modalTitle}
    {modalDetail}
    {toast}
    onNavigateDrawer={navigateDrawer}
    onBackDrawer={backDrawer}
    onCloseDrawer={() => {
      drawer = null
      drawerHistory = []
    }}
    onSellRepo={(repo) => focusMarket('sell', repo)}
    onForgetMemory={(sh, seq) => void forgetMemoryAction(sh, seq, actionDeps)}
    onRefresh={load}
    onClosePalette={() => (paletteOpen = false)}
    onResolveToken={(v) => {
      modalMode = 'none'
      tokenResolver?.(v)
      tokenResolver = null
    }}
    onResolveConfirm={(ok) => {
      modalMode = 'none'
      confirmResolver?.(ok)
      confirmResolver = null
    }}
    onToast={showToast}
  />
{/if}

<style>
  .boot {
    display: grid;
    place-items: center;
    min-height: 100vh;
    color: var(--mut);
    font-size: var(--text-body);
  }
  .shell {
    display: grid;
    grid-template-columns: 224px minmax(0, 1fr);
    min-height: 100vh;
    max-width: 1360px;
    margin: 0 auto;
  }
  .center {
    min-width: 0;
    display: flex;
    flex-direction: column;
    min-height: 100vh;
  }
  .global-alert {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding: 0.65rem 1.5rem;
    font-size: var(--text-sm);
    border-bottom: 1px solid var(--line);
  }
  .global-alert.bad {
    background: var(--bad-soft);
    border-bottom-color: var(--bad-line);
    color: #fecaca;
  }
  .global-alert.amber {
    background: var(--amber-soft);
    border-bottom-color: var(--amber-line);
    color: #fde68a;
  }
  .ap-info {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .ap-acts {
    display: flex;
    align-items: center;
    gap: 0.45rem;
  }
  .alert-btn {
    border: 0;
    border-radius: 7px;
    padding: 0.3rem 0.75rem;
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
  }
  .alert-btn.bad { background: var(--bad); color: #161312; }
  .alert-btn.amber { background: var(--amber); color: #161312; }
  .alert-btn.ghost {
    background: transparent;
    border: 1px solid var(--line2);
    color: var(--ink);
  }
  .mut { color: var(--mut); }

  .mob-bar,
  .mob-net-drawer {
    display: none;
  }

  @media (max-width: 960px) and (min-width: 721px) {
    .shell { grid-template-columns: 64px minmax(0, 1fr); }
  }
  @media (max-width: 720px) {
    .shell { grid-template-columns: 1fr; padding-bottom: 64px; }
    .mob-bar {
      display: flex;
      align-items: center;
      justify-content: space-between;
      gap: 0.75rem;
      padding: 0.65rem 1rem;
      background: var(--bg-deep);
      border-bottom: 1px solid var(--line);
      position: sticky;
      top: 0;
      z-index: 35;
    }
    .mob-brand {
      display: inline-flex;
      align-items: center;
      gap: 0.45rem;
      background: none;
      border: 0;
      padding: 0;
      color: var(--ink);
      font-size: 16px;
      font-weight: 700;
      letter-spacing: -0.03em;
      cursor: pointer;
    }
    .mob-brand svg { border-radius: 6px; border: 1px solid var(--line); }
    .mob-right { display: flex; align-items: center; gap: 0.4rem; }
    .mob-net {
      display: inline-flex;
      align-items: center;
      gap: 0.3rem;
      font-size: 11px;
      font-weight: 700;
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      padding: 0.22rem 0.5rem;
      border-radius: 999px;
      border: 1px solid var(--line);
      background: var(--surf);
      color: var(--mut);
      cursor: pointer;
    }
    .mob-net.amber {
      border-color: #f7991b;
      background: rgba(247, 153, 27, 0.14);
      color: #f7991b;
    }
    .mob-net.emerald {
      border-color: #10b981;
      background: rgba(16, 185, 129, 0.14);
      color: #10b981;
    }
    .mob-net .dot {
      width: 6px;
      height: 6px;
      border-radius: 50%;
      background: currentColor;
    }
    .mob-net .dot.off {
      background: var(--bad);
    }
    .mob-ico {
      background: var(--surf);
      border: 1px solid var(--line);
      border-radius: 7px;
      color: var(--mut);
      font-size: 13px;
      padding: 0.24rem 0.48rem;
      cursor: pointer;
    }
    .mob-ico.on {
      border-color: var(--amber-line);
      color: var(--amber);
    }
    .mob-jump {
      background: var(--surf);
      border: 1px solid var(--line2);
      border-radius: 7px;
      color: var(--mut);
      font-family: 'JetBrains Mono', ui-monospace, monospace;
      font-size: 11.5px;
      padding: 0.28rem 0.5rem;
      cursor: pointer;
    }
    .mob-net-drawer {
      display: flex;
      flex-direction: column;
      gap: 0.45rem;
      padding: 0.75rem 1rem;
      background: var(--surf);
      border-bottom: 1px solid var(--line);
    }
    .mnd-head {
      display: flex;
      align-items: center;
      justify-content: space-between;
      font-size: 12.5px;
    }
    .mnd-x {
      background: none;
      border: 0;
      color: var(--mut);
      cursor: pointer;
    }
    .mnd-chk {
      display: flex;
      align-items: center;
      gap: 0.35rem;
      font-size: 11.5px;
      font-family: 'JetBrains Mono', ui-monospace, monospace;
    }
    .mnd-btn {
      border: 0;
      border-radius: 7px;
      padding: 0.45rem 0.7rem;
      font-size: 12px;
      font-weight: 700;
      cursor: pointer;
    }
    .mnd-btn.amber { background: #f7991b; color: #120e0c; }
    .mnd-btn.emerald { background: #10b981; color: #052218; }
    .mnd-msg { font-size: 11.5px; color: var(--amber); }
  }
</style>
