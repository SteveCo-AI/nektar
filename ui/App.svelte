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
    forgetMemoryAction,
    requestFaucetAction
  } from './lib/appActions'
  import AuthGate from './components/AuthGate.svelte'
  import Sidebar from './components/Sidebar.svelte'
  import MemoriesView from './components/MemoriesView.svelte'
  import MarketView from './components/MarketView.svelte'
  import WalletView from './components/WalletView.svelte'
  import SettingsView from './components/SettingsView.svelte'
  import AppOverlays from './components/AppOverlays.svelte'

  let s = $state<State | null>(null)
  let dockedApps = $state<DockClient[]>([])
  let needsAuth = $state(false)
  let live = $state(false)
  let tab = $state<NavTab>('memories')
  let settingsSub = $state<'hubs' | 'system'>('hubs')
  let marketModeReq = $state<{ mode: 'buy' | 'sell' | 'box'; domain?: string; sats?: number; seq: number } | null>(null)
  let marketModeSeq = 0
  let hashVerifyToken = $state<string>('')
  let drawer = $state<DrawerTarget>(null)
  let paletteOpen = $state(false)
  let paletteInitialMode = $state<'cmd' | 'ask'>('cmd')
  let dockOpen = $state(false)
  let capsuleFile = $state<File | null>(null)
  let ingestOpen = $state(false)
  let ingestFiles = $state<File[]>([])
  let overlaysRef = $state<{ openCapsulePicker: () => void } | null>(null)
  let dragDepth = $state(0)
  let openRepoRequest = $state<{ repo: string; seq: number } | null>(null)
  let openRepoSeq = 0
  let faucetBusy = $state(false)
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
      document.title = s && s.treasury.sats > 0 ? `${fmtSats(s.treasury.sats)} sats · nektar` : 'nektar · Verifiable AI Memory'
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
    tab = 'market'
    marketModeSeq += 1
    marketModeReq = { mode, domain, sats, seq: marketModeSeq }
  }

  async function requestFaucet() {
    faucetBusy = true
    try {
      await requestFaucetAction(actionDeps)
    } finally {
      faucetBusy = false
    }
  }

  function openMemoryRepo(repoName: string) {
    tab = 'memories'
    openRepoSeq += 1
    openRepoRequest = { repo: repoName, seq: openRepoSeq }
  }

  function openPalette(mode: 'cmd' | 'ask' = 'cmd') {
    paletteInitialMode = mode
    paletteOpen = true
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
    const nkt = list.find((f) => f.name.toLowerCase().endsWith('.nkt'))
    if (nkt) capsuleFile = nkt
    else {
      ingestFiles = list
      ingestOpen = true
    }
  }

  const commands = $derived(
    buildAppCommands({
      s,
      focusMarket: (m) => focusMarket(m),
      setTab: (t) => (tab = t),
      openHubs: () => {
        settingsSub = 'hubs'
        tab = 'settings'
      },
      openSystem: () => {
        settingsSub = 'system'
        tab = 'settings'
      },
      openDock: () => (dockOpen = true),
      openIngest: () => {
        ingestFiles = []
        ingestOpen = true
      },
      openCapsulePicker: () => overlaysRef?.openCapsulePicker(),
      openMemoryRepo,
      requestFaucet: () => void requestFaucet(),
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

  function onGlobalKey(e: KeyboardEvent) {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
      e.preventDefault()
      if (paletteOpen) paletteOpen = false
      else openPalette('cmd')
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
      {dockedCount}
      {detectedUndocked}
      pendingApprovals={pendingApprovals.length}
      connectedHubs={s.net.hosts?.length ?? 0}
      onSelect={(t) => (tab = t)}
      onOpenDock={() => (dockOpen = true)}
      onOpenPalette={openPalette}
    />

    <main class="center">
      {#if killSwitchOn || watchdogPaused}
        <div class="global-alert bad" role="alert">
          <span>
            <strong>{killSwitchOn ? 'Trading paused' : 'Safety pause active'}:</strong>
            {killSwitchOn ? 'Autonomous buying and selling are turned off.' : (s.autonomy?.watchdog?.pausedReason || 'Safety breaker tripped.')}
          </span>
          <button class="alert-btn bad" onclick={() => void resumeSpendGuard()}>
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
            <button class="alert-btn amber" onclick={() => void decideApprovalAction(pendingApprovals[0].id, true, actionDeps)}>Approve</button>
            <button class="alert-btn ghost" onclick={() => void decideApprovalAction(pendingApprovals[0].id, false, actionDeps)}>Deny</button>
          </div>
        </div>
      {/if}

      {#if tab === 'memories'}
        <MemoriesView
          {s}
          {pulse}
          {dockedCount}
          {detectedUndocked}
          {faucetBusy}
          initialVerifyToken={hashVerifyToken}
          {openRepoRequest}
          onClearVerifyToken={() => (hashVerifyToken = '')}
          onOpenDock={() => (dockOpen = true)}
          onOpenIngest={() => {
            ingestFiles = []
            ingestOpen = true
          }}
          onOpenCapsulePicker={() => overlaysRef?.openCapsulePicker()}
          onRequestFaucet={() => void requestFaucet()}
          onSellMemory={(repo) => focusMarket('sell', repo)}
          onInspectMemory={(m: FeedFragment) => (drawer = { kind: 'memory', item: m })}
          onInspectReceipt={(r: Receipt) => (drawer = { kind: 'receipt', item: r })}
          onForgetMemory={(sh, seq) => void forgetMemoryAction(sh, seq, actionDeps)}
          onRefresh={load}
          onToast={showToast}
        />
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
    bind:this={overlaysRef}
    {dragDepth}
    drawer={liveDrawer}
    {pulse}
    {paletteOpen}
    initialPaletteMode={paletteInitialMode}
    {commands}
    repos={s.repos ?? []}
    watchedRepos={s.watchedRepos ?? []}
    treasuryFunded={s.treasury.funded}
    {capsuleFile}
    {ingestOpen}
    {ingestFiles}
    {dockOpen}
    {modalMode}
    {modalTitle}
    {modalDetail}
    {toast}
    onPickCapsuleFile={(f) => (capsuleFile = f)}
    onCloseDrawer={() => (drawer = null)}
    onClosePalette={() => (paletteOpen = false)}
    onCloseCapsule={() => (capsuleFile = null)}
    onCloseIngest={() => {
      ingestOpen = false
      ingestFiles = []
    }}
    onCloseDock={() => {
      dockOpen = false
      void loadDock()
    }}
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
    onRefresh={load}
    onImportedRepo={openMemoryRepo}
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
    grid-template-columns: 196px minmax(0, 1fr);
    min-height: 100vh;
    max-width: 1280px;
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
  .alert-btn.bad { background: var(--bad); color: #09090b; }
  .alert-btn.amber { background: var(--amber); color: #09090b; }
  .alert-btn.ghost {
    background: transparent;
    border: 1px solid var(--line2);
    color: var(--ink);
  }
  .mut { color: var(--mut); }

  @media (max-width: 960px) and (min-width: 721px) {
    .shell { grid-template-columns: 64px minmax(0, 1fr); }
  }
  @media (max-width: 720px) {
    .shell { grid-template-columns: 1fr; padding-bottom: 64px; }
  }
</style>
