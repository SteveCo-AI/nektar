<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    DealFeedEntry,
    DockClient,
    DrawerTarget,
    FeedFragment,
    MarketTapeEvent,
    NavTab,
    PeerInfo,
    PulseSignal,
    Receipt,
    RoleMode,
    State
  } from './lib/types'
  import { fmtSats } from './lib/format'
  import { operatorFetch, registerOperatorPrompter } from './lib/api'
  import './lib/appTheme.css'
  import {
    approveStarterPolicyAction,
    buildAppCommands,
    createAppEventSource,
    decideApprovalAction,
    forgetMemoryAction
  } from './lib/appActions'
  import AuthGate from './components/AuthGate.svelte'
  import Sidebar from './components/Sidebar.svelte'
  import OverviewView from './components/OverviewView.svelte'
  import MemoriesView from './components/MemoriesView.svelte'
  import DockView from './components/DockView.svelte'
  import MarketView from './components/MarketView.svelte'
  import WalletView from './components/WalletView.svelte'
  import CommandsView from './components/CommandsView.svelte'
  import SettingsView from './components/SettingsView.svelte'
  import AppOverlays from './components/AppOverlays.svelte'

  let s = $state<State | null>(null)
  let dockedApps = $state<DockClient[]>([])
  let needsAuth = $state(false)
  let live = $state(false)
  let tab = $state<NavTab>('overview')
  let roleMode = $state<RoleMode>('operator')
  let settingsSub = $state<'system' | 'telemetry' | 'hubs'>('system')
  let marketModeReq = $state<{ mode: 'buy' | 'sell' | 'box'; domain?: string; sats?: number; seq: number } | null>(null)
  let marketModeSeq = 0
  let hashVerifyToken = $state<string>('')
  let drawer = $state<DrawerTarget>(null)
  let paletteOpen = $state(false)
  let incomingCapsule = $state<File | null>(null)
  let incomingFiles = $state<File[]>([])
  let dragDepth = $state(0)
  let openRepoRequest = $state<{
    repo: string
    path?: string
    tab?: 'files' | 'history' | 'anchors' | 'receipts'
    seq: number
  } | null>(null)
  let openRepoSeq = 0
  let memoriesTabRequest = $state<{ listTab: 'memories' | 'receipts'; seq: number } | null>(null)
  let memoriesTabSeq = 0
  let toast = $state<{ msg: string; isErr: boolean } | null>(null)
  let toastTimer: ReturnType<typeof setTimeout> | null = null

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

  function setRoleMode(next: RoleMode) {
    roleMode = next
    try {
      localStorage.setItem('nektar-role-mode', next)
    } catch {}
    if (next === 'ai' && (tab === 'market' || tab === 'wallet' || tab === 'system')) {
      tab = 'overview'
    }
  }

  function selectTab(next: NavTab) {
    if ((next === 'market' || next === 'wallet' || next === 'system') && roleMode === 'ai') {
      setRoleMode('operator')
    }
    tab = next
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
    selectTab('market')
    marketModeSeq += 1
    marketModeReq = { mode, domain, sats, seq: marketModeSeq }
  }

  function openMemoryRepo(
    repoName: string,
    path?: string,
    drawerTab?: 'files' | 'history' | 'anchors' | 'receipts'
  ) {
    drawer = null
    tab = 'memories'
    openRepoSeq += 1
    openRepoRequest = { repo: repoName, path, tab: drawerTab, seq: openRepoSeq }
  }

  function openMemoriesTab(listTab: 'memories' | 'receipts') {
    drawer = null
    tab = 'memories'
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
    const nkt = list.find((f) => f.name.toLowerCase().endsWith('.nkt'))
    if (nkt) incomingCapsule = nkt
    else incomingFiles = list
  }

  const commands = $derived(
    buildAppCommands({
      s,
      roleMode,
      setRoleMode,
      focusMarket: (m) => focusMarket(m),
      setTab: selectTab,
      openHubs: () => {
        settingsSub = 'hubs'
        selectTab('system')
      },
      openSystem: () => {
        settingsSub = 'system'
        selectTab('system')
      },
      openMemoryRepo,
      approveStarterPolicy: () => void approveStarterPolicyAction(s?.network, actionDeps)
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
  const pendingApprovals = $derived(s?.automation?.pending ?? [])
  const killSwitchOn = $derived(Boolean(s?.autonomy?.killSwitch))
  const watchdogPaused = $derived(Boolean(s?.autonomy?.watchdog?.spendPaused))
  const memoryCount = $derived(Math.max(s?.repos?.length ?? 0, s?.memory?.shards ?? 0))
  const isDesktopCustody = $derived((s?.treasury?.walletMode ?? 'embedded') === 'client')

  function onGlobalKey(e: KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault()
      paletteOpen = !paletteOpen
    }
  }

  onMount(() => {
    try {
      const saved = localStorage.getItem('nektar-role-mode')
      if (saved === 'ai' || saved === 'operator') roleMode = saved
    } catch {}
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
      {roleMode}
      {live}
      network={s.network}
      sats={s.treasury.sats}
      {isDesktopCustody}
      {memoryCount}
      {dockedCount}
      {detectedUndocked}
      pendingApprovals={pendingApprovals.length}
      connectedHubs={s.net.hosts?.length ?? 0}
      onSelect={selectTab}
      onRoleModeChange={setRoleMode}
      onOpenPalette={() => (paletteOpen = true)}
    />

    <main class="center">
      <!-- Compact Mobile Top Header (exposes Role Focus Switch + Jump on <= 720px) -->
      <header class="mob-bar" aria-label="Mobile navigation header">
        <button type="button" class="mob-brand" onclick={() => selectTab('overview')}>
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
          <div class="mob-seg" role="tablist" aria-label="Workspace focus">
            <button type="button" class:on={roleMode === 'ai'} onclick={() => setRoleMode('ai')}>AI</button>
            <button type="button" class:on={roleMode === 'operator'} onclick={() => setRoleMode('operator')}>Operator</button>
          </div>
          <button type="button" class="mob-jump" onclick={() => (paletteOpen = true)} aria-label="Quick jump">⌘K</button>
        </div>
      </header>

      {#if killSwitchOn || watchdogPaused}
        <div class="global-alert bad" role="alert">
          <span>
            <strong>{killSwitchOn ? 'Trading paused' : 'Safety pause active'}:</strong>
            {killSwitchOn ? 'Autonomous buying and selling are turned off.' : (s.autonomy?.watchdog?.pausedReason || 'Safety breaker tripped.')}
          </span>
          <button type="button" class="alert-btn bad" onclick={() => void resumeSpendGuard()}>
            {killSwitchOn ? 'Resume' : 'Reset'}
          </button>
        </div>
      {/if}

      {#if pendingApprovals.length > 0}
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

      {#if tab === 'overview'}
        <OverviewView
          {s}
          {roleMode}
          {live}
          {pulse}
          {dockedApps}
          onNavigate={selectTab}
          onOpenMemoriesTab={openMemoriesTab}
          onRoleModeChange={setRoleMode}
          onOpenRepo={openMemoryRepo}
          onInspectMemory={(m: FeedFragment) => (drawer = { kind: 'memory', item: m })}
          onInspectReceipt={(r: Receipt) => (drawer = { kind: 'receipt', item: r })}
          onInspectDeal={(d: DealFeedEntry) => (drawer = { kind: 'deal', item: d })}
          onRefresh={load}
          onToast={showToast}
        />
      {:else if tab === 'memories'}
        <MemoriesView
          {s}
          {pulse}
          initialVerifyToken={hashVerifyToken}
          {openRepoRequest}
          {memoriesTabRequest}
          {incomingFiles}
          {incomingCapsule}
          onClearVerifyToken={() => (hashVerifyToken = '')}
          onClearIncoming={() => {
            incomingFiles = []
            incomingCapsule = null
          }}
          onSellMemory={(repo) => focusMarket('sell', repo)}
          onInspectMemory={(m: FeedFragment) => (drawer = { kind: 'memory', item: m })}
          onInspectReceipt={(r: Receipt) => (drawer = { kind: 'receipt', item: r })}
          onForgetMemory={(sh, seq) => void forgetMemoryAction(sh, seq, actionDeps)}
          onRefresh={load}
          onToast={showToast}
        />
      {:else if tab === 'apps'}
        <DockView onDockChanged={() => void loadDock()} onToast={showToast} />
      {:else if tab === 'market'}
        <MarketView
          {s}
          {pulse}
          modeRequest={marketModeReq}
          onInspectDeal={(d: DealFeedEntry) => (drawer = { kind: 'deal', item: d })}
          onInspectPeer={(p: PeerInfo) => (drawer = { kind: 'peer', item: p })}
          onInspectReceipt={(r: Receipt) => (drawer = { kind: 'receipt', item: r })}
          onRefresh={load}
          onToast={showToast}
        />
      {:else if tab === 'wallet'}
        <WalletView {s} {pulse} onRefresh={load} onToast={showToast} onConfirm={askConfirm} />
      {:else if tab === 'commands'}
        <CommandsView {s} {roleMode} onToast={showToast} />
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
    drawer={liveDrawer}
    {pulse}
    {paletteOpen}
    {commands}
    {modalMode}
    {modalTitle}
    {modalDetail}
    {toast}
    onCloseDrawer={() => (drawer = null)}
    onOpenRepo={(repoName, path) => openMemoryRepo(repoName, path, 'files')}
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

  .mob-bar {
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
    .mob-right { display: flex; align-items: center; gap: 0.5rem; }
    .mob-seg {
      display: inline-flex;
      background: var(--bg);
      border: 1px solid var(--line);
      border-radius: 7px;
      padding: 2px;
      gap: 2px;
    }
    .mob-seg button {
      background: transparent;
      border: 0;
      color: var(--mut);
      font-size: 12px;
      font-weight: 500;
      padding: 0.24rem 0.55rem;
      border-radius: 5px;
      cursor: pointer;
    }
    .mob-seg button.on { background: var(--surf); color: var(--ink); font-weight: 600; }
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
  }
</style>
