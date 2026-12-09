<script lang="ts">
  import { onMount } from 'svelte'
  import { fly } from 'svelte/transition'
  import type {
    DockClient,
    DockVerifyClientReport,
    PlaygroundTab,
    PulseSignal,
    State
  } from '../lib/types'
  import { mcpJsonRpc, postJSON } from '../lib/api'
  import { isDockLiveState, summarizeDockVerification } from '../lib/playground'
  import { panelFly } from '../lib/motion'
  import type { ResolvedTheme } from '../lib/theme'
  import PlaygroundChatTab from './playground/PlaygroundChatTab.svelte'
  import PlaygroundDocksTab from './playground/PlaygroundDocksTab.svelte'
  import PlaygroundWireTab from './playground/PlaygroundWireTab.svelte'
  import PlaygroundToolTesterTab from './playground/PlaygroundToolTesterTab.svelte'

  interface Props {
    s: State
    dockedApps: DockClient[]
    pulse?: PulseSignal | null
    initialTab?: PlaygroundTab
    initialTabSeq?: number
    scopedMemory?: string
    onClearScopedMemory?: () => void
    onTabChange?: (tab: PlaygroundTab) => void
    marketEnabled: boolean
    theme: ResolvedTheme
    onOpenMemory: (shard: string, seq?: number, opts?: { receipt?: string; cite?: number }) => void
    onInspectReceipt: (token: string) => void
    onOpenAppsSheet: () => void
    onRefreshDock: () => Promise<void>
    onAskMarket: (question: string) => Promise<void>
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    dockedApps,
    pulse = null,
    initialTab = 'chat',
    initialTabSeq = 0,
    scopedMemory = '',
    onClearScopedMemory,
    onTabChange,
    marketEnabled,
    theme,
    onOpenMemory,
    onInspectReceipt,
    onOpenAppsSheet,
    onRefreshDock,
    onAskMarket,
    onRefresh,
    onToast
  }: Props = $props()

  let activeTab = $state<PlaygroundTab>('chat')
  let mcpToolCount = $state(5)
  let mcpAppResourceUri = $state('ui://nektar/grounded-answer')
  let mcpReady = $state(false)
  let availableTools = $state<Array<{ name: string; description?: string }>>([])

  let reportsById = $state<Record<string, DockVerifyClientReport>>({})
  let verifyingTarget = $state('')
  let lastVerifiedAt = $state(0)
  let listeningClientId = $state('')
  let listeningBaselineCalls = $state(0)
  let tabsEl = $state<HTMLDivElement | null>(null)
  let indicator = $state({ x: 0, y: 0, w: 0, h: 0, ready: false })

  const dockSummary = $derived(summarizeDockVerification(dockedApps, reportsById))
  const wireEventCount = $derived((s.xray ?? []).length)

  function measureActiveTab() {
    if (!tabsEl) return
    const activeBtn = tabsEl.querySelector<HTMLButtonElement>('button[aria-selected="true"]')
    if (!activeBtn) return
    indicator = {
      x: activeBtn.offsetLeft,
      y: activeBtn.offsetTop,
      w: activeBtn.offsetWidth,
      h: activeBtn.offsetHeight,
      ready: true
    }
  }

  $effect(() => {
    const _sync = `${activeTab}:${dockSummary.live}:${dockSummary.needsAttention}:${dockSummary.configured}:${wireEventCount}`
    if (!_sync || !tabsEl) return
    requestAnimationFrame(measureActiveTab)
  })

  onMount(() => {
    if (!tabsEl || typeof ResizeObserver === 'undefined') return
    const ro = new ResizeObserver(() => measureActiveTab())
    ro.observe(tabsEl)
    return () => ro.disconnect()
  })

  let lastAppliedInitialTabSeq = -1
  $effect(() => {
    if (initialTabSeq !== lastAppliedInitialTabSeq) {
      lastAppliedInitialTabSeq = initialTabSeq
      activeTab = initialTab
    }
  })

  // Detect live SSE flip when user is listening for a specific AI client!
  $effect(() => {
    if (!listeningClientId) return
    const target = dockedApps.find((c) => c.id === listeningClientId)
    if (!target) return
    const curCalls = target.calls ?? 0
    if ((curCalls > listeningBaselineCalls) || (listeningBaselineCalls === 0 && isDockLiveState(target))) {
      const label = target.label
      const cid = target.id
      listeningClientId = ''
      onToast(`${label} connected live via MCP!`)
      void runDockVerify(cid)
    }
  })

  // Auto-refresh verified dock reports when live dock_activity / dock_updated SSE arrives while viewing Docks tab.
  let lastHandledPulseSeq = 0
  $effect(() => {
    if (!pulse || pulse.seq === lastHandledPulseSeq) return
    lastHandledPulseSeq = pulse.seq
    if (pulse.event === 'dock_activity' || pulse.event === 'dock_updated') {
      void onRefreshDock()
    }
  })

  onMount(() => {
    void (async () => {
      try {
        const initRes = await mcpJsonRpc<{ capabilities?: Record<string, unknown> }>(
          'initialize',
          {
            protocolVersion: '2025-06-18',
            capabilities: {},
            clientInfo: { name: 'nektar-playground', version: '0.1.0' }
          },
          'pg-init'
        )
        const listRes = await mcpJsonRpc<{
          tools?: Array<{ name: string; description?: string; _meta?: { ui?: { resourceUri?: string } } }>
        }>('tools/list', {}, 'pg-tools')
        const tools = listRes.data?.result?.tools ?? []
        if (tools.length > 0) {
          mcpToolCount = tools.length
          availableTools = tools.map((t) => ({ name: t.name, description: t.description }))
        }
        const gaTool = tools.find((t) => t.name === 'groundedAnswer')
        if (gaTool?._meta?.ui?.resourceUri) mcpAppResourceUri = gaTool._meta.ui.resourceUri
        mcpReady = Boolean(initRes.ok && listRes.ok)
      } catch {
        mcpReady = false
      }
    })()
  })

  async function runDockVerify(clientId: string) {
    if (verifyingTarget) return
    verifyingTarget = clientId
    try {
      const r = await postJSON<{
        ok?: boolean
        verifiedAt?: number
        durationMs?: number
        summary?: { total: number; verified: number; ready: number; needsRepair: number }
        reports?: DockVerifyClientReport[]
        error?: string
      }>('/v1/dock/verify', { client: clientId })
      if (!r.ok || r.data.error) {
        onToast(r.data.error ?? `Dock verification failed (${r.status})`, true)
        return
      }
      const next = { ...reportsById }
      for (const rep of r.data.reports ?? []) {
        next[rep.clientId] = rep
      }
      reportsById = next
      lastVerifiedAt = r.data.verifiedAt ?? Date.now()
      await onRefreshDock()
      if (clientId === 'all') {
        const sum = r.data.summary
        const detail = sum
          ? `Verified ${sum.total} app(s): ${sum.verified} live, ${sum.ready} ready${sum.needsRepair > 0 ? `, ${sum.needsRepair} need repair` : ''}`
          : 'Dock verification complete'
        onToast(detail, (sum?.needsRepair ?? 0) > 0)
      } else {
        const rep = (r.data.reports ?? [])[0]
        if (rep) {
          onToast(`${rep.label}: ${rep.overall.replace('_', ' ')}`, rep.overall === 'needs_repair')
        }
      }
    } finally {
      verifyingTarget = ''
    }
  }

  function selectTab(next: PlaygroundTab) {
    activeTab = next
    onTabChange?.(next)
  }

  async function startListeningForClient(clientId: string, label: string, promptText: string) {
    await navigator.clipboard.writeText(promptText).catch(() => {})
    const cur = dockedApps.find((c) => c.id === clientId)
    listeningBaselineCalls = cur?.calls ?? 0
    listeningClientId = clientId
    onToast(`Prompt copied — paste in ${label} (listening via SSE…)`)
  }
</script>

<div class="pg-workbench" data-testid="playground-workbench">
  <!-- Compact Flat 4-Tab Bar -->
  <div class="pg-top">
    <div class="pg-tabs" role="tablist" aria-label="Playground views" bind:this={tabsEl}>
      <span
        class="tab-slider"
        class:ready={indicator.ready}
        aria-hidden="true"
        style={`transform: translate3d(${indicator.x}px, ${indicator.y}px, 0); width: ${indicator.w}px; height: ${indicator.h}px;`}
      ></span>

      <button
        type="button"
        role="tab"
        data-testid="pg-tab-chat"
        aria-selected={activeTab === 'chat'}
        class:on={activeTab === 'chat'}
        onclick={() => selectTab('chat')}
      >
        Test Chat
      </button>

      <button
        type="button"
        role="tab"
        data-testid="pg-tab-docks"
        aria-selected={activeTab === 'docks'}
        class:on={activeTab === 'docks'}
        onclick={() => selectTab('docks')}
      >
        Active AI Docks
        {#if dockSummary.needsAttention > 0}
          <span class="tab-badge warn">{dockSummary.needsAttention}</span>
        {:else if dockSummary.live > 0}
          <span class="tab-badge ok">{dockSummary.live} live</span>
        {:else if dockSummary.configured > 0}
          <span class="tab-badge mut">{dockSummary.configured}</span>
        {/if}
      </button>

      <button
        type="button"
        role="tab"
        data-testid="pg-tab-wire"
        aria-selected={activeTab === 'wire'}
        class:on={activeTab === 'wire'}
        onclick={() => selectTab('wire')}
      >
        Live Wire
        {#if wireEventCount > 0}
          <span class="tab-badge mut">{wireEventCount}</span>
        {/if}
      </button>

      <button
        type="button"
        role="tab"
        data-testid="pg-tab-tools"
        aria-selected={activeTab === 'tools'}
        class:on={activeTab === 'tools'}
        onclick={() => selectTab('tools')}
      >
        Tools &amp; Hooks
      </button>
    </div>

    <div class="pg-status">
      <span class="mcp-pill mono xs">
        <span class="s-dot" class:ok={mcpReady}></span>
        /mcp · {mcpToolCount} tools · SEP-1865
      </span>
      {#if activeTab !== 'docks'}
        <button
          type="button"
          class="verify-quick-btn"
          disabled={verifyingTarget !== ''}
          onclick={() => {
            selectTab('docks')
            void runDockVerify('all')
          }}
        >
          {verifyingTarget === 'all' ? 'Verifying…' : 'Verify docks'}
        </button>
      {/if}
    </div>
  </div>

  <!-- Active Tab Surface -->
  {#key activeTab}
    <div class="pg-panel" in:fly={panelFly({ y: 5, duration: 170 })}>
      {#if activeTab === 'chat'}
        <PlaygroundChatTab
          {s}
          {dockSummary}
          {scopedMemory}
          {onClearScopedMemory}
          {marketEnabled}
          {theme}
          {mcpReady}
          {mcpToolCount}
          {mcpAppResourceUri}
          {onOpenMemory}
          {onInspectReceipt}
          onOpenDocksTab={() => selectTab('docks')}
          {onAskMarket}
          {onRefresh}
          {onToast}
        />
      {:else if activeTab === 'docks'}
        <PlaygroundDocksTab
          clients={dockedApps}
          {reportsById}
          summary={dockSummary}
          {verifyingTarget}
          {listeningClientId}
          {lastVerifiedAt}
          onVerify={runDockVerify}
          onStartListening={startListeningForClient}
          onStopListening={() => (listeningClientId = '')}
          {onOpenAppsSheet}
          {onRefreshDock}
          {onToast}
        />
      {:else if activeTab === 'wire'}
        <PlaygroundWireTab
          {s}
          {dockedApps}
          {onOpenMemory}
          onOpenDocksTab={() => (activeTab = 'docks')}
          onOpenChatTab={() => (activeTab = 'chat')}
        />
      {:else}
        <PlaygroundToolTesterTab {availableTools} {onRefresh} {onToast} />
      {/if}
    </div>
  {/key}
</div>

<style>
  .pg-workbench {
    max-width: 1260px;
    margin: 0 auto;
    padding: 0.95rem 1.4rem 2.2rem;
    display: flex;
    flex-direction: column;
    gap: 0.85rem;
  }
  .pg-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.65rem;
  }
  .pg-tabs {
    position: relative;
    display: inline-flex;
    flex-wrap: wrap;
    gap: 0.25rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 3px;
  }
  .tab-slider {
    position: absolute;
    top: 0;
    left: 0;
    border-radius: 6px;
    background: var(--surf2);
    border: 1px solid var(--line);
    box-shadow: 0 1px 3px rgba(0, 0, 0, 0.14);
    pointer-events: none;
    opacity: 0;
    z-index: 0;
    box-sizing: border-box;
    transition:
      transform 220ms var(--ease),
      width 220ms var(--ease),
      height 220ms var(--ease),
      opacity 140ms var(--ease);
  }
  .tab-slider.ready {
    opacity: 1;
  }
  .pg-tabs button {
    position: relative;
    z-index: 1;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    background: none;
    border: 0;
    border-radius: 6px;
    padding: 0.36rem 0.78rem;
    font-size: 13px;
    font-weight: 500;
    color: var(--mut);
    cursor: pointer;
    transition: color 140ms var(--ease), transform 110ms var(--ease);
  }
  .pg-tabs button:hover {
    color: var(--ink);
  }
  .pg-tabs button:active {
    transform: scale(0.98);
  }
  .pg-tabs button.on {
    color: var(--ink);
    font-weight: 600;
  }
  .pg-panel {
    min-width: 0;
  }
  .tab-badge {
    font-family: var(--mono);
    font-size: 10.5px;
    padding: 0.06rem 0.38rem;
    border-radius: 999px;
    background: var(--bg-deep);
    color: var(--mut);
    transition: background-color 180ms var(--ease), color 180ms var(--ease);
  }
  .tab-badge.ok {
    background: var(--ok-soft);
    color: var(--ok);
  }
  .tab-badge.warn {
    background: var(--amber-soft);
    color: var(--amber);
  }
  .pg-status {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .mcp-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    color: var(--mut);
  }
  .s-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut);
    transition: background-color 220ms var(--ease);
  }
  .s-dot.ok {
    background: var(--ok);
    animation: nektar-sonar 2.8s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .verify-quick-btn {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.32rem 0.7rem;
    font-size: 12px;
    font-weight: 500;
    color: var(--ink2);
    cursor: pointer;
    transition: border-color 150ms var(--ease), color 150ms var(--ease), transform 110ms var(--ease);
  }
  .verify-quick-btn:hover:not(:disabled) {
    color: var(--ink);
    border-color: var(--amber);
  }
  .verify-quick-btn:active:not(:disabled) {
    transform: scale(0.97);
  }
  .verify-quick-btn:disabled {
    opacity: 0.55;
    cursor: default;
  }
  @media (max-width: 720px) {
    .pg-workbench {
      padding: 0.75rem 0.85rem 1.8rem;
    }
  }
</style>
