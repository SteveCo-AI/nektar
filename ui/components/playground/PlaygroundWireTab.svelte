<script lang="ts">
  import { flip } from 'svelte/animate'
  import { fly } from 'svelte/transition'
  import type { DockClient, State } from '../../lib/types'
  import { firstLine, prettyMemoryName, shortHash } from '../../lib/format'
  import { motionDuration, panelFly } from '../../lib/motion'
  import { formatSeenAgoMs, isDockLiveState } from '../../lib/playground'

  interface Props {
    s: State
    dockedApps: DockClient[]
    onOpenMemory: (shard: string, seq?: number) => void
    onInspectReceipt?: (token: string) => void
    onOpenDocksTab: () => void
    onOpenChatTab: () => void
  }

  let { s, dockedApps, onOpenMemory, onInspectReceipt, onOpenDocksTab, onOpenChatTab }: Props = $props()

  let actionFilter = $state<'all' | 'recall' | 'remember' | 'ground' | 'proxy'>('all')
  let clientFilter = $state<string>('all')
  let clearedAfterTs = $state<number>(0)
  let copiedWire = $state(false)

  const liveApps = $derived(dockedApps.filter((c) => isDockLiveState(c)))
  const events = $derived((s.xray ?? []).filter((ev) => (ev.at ?? 0) >= clearedAfterTs))
  const decisionChain = $derived(s.decisionChain ?? [])

  async function copyWireJson() {
    await navigator.clipboard.writeText(JSON.stringify(filteredEvents, null, 2)).catch(() => {})
    copiedWire = true
    setTimeout(() => (copiedWire = false), 1500)
  }

  function clearWireView() {
    clearedAfterTs = Date.now()
  }

  const clientNames = $derived.by(() => {
    const names = new Set<string>()
    for (const ev of events) {
      if (ev.agent) names.add(ev.agent)
    }
    for (const app of liveApps) {
      names.add(app.label)
    }
    return Array.from(names).sort()
  })

  const filteredEvents = $derived.by(() => {
    return events.filter((ev) => {
      if (actionFilter !== 'all' && ev.action !== actionFilter) return false
      if (clientFilter !== 'all' && ev.agent !== clientFilter) return false
      return true
    })
  })
</script>

<section class="wire-card" aria-label="Live External AI MCP Wire">
  <header class="wr-bar">
    <div class="wr-left">
      <span class="pulse-dot" aria-hidden="true"></span>
      <strong>Live MCP &amp; Proxy Wire</strong>
      <span class="mut xs mono">{events.length} recent event{events.length === 1 ? '' : 's'} · zero-poll SSE</span>
    </div>

    <div class="wr-controls">
      <select class="wr-select" aria-label="Filter by AI client" bind:value={clientFilter}>
        <option value="all">All clients</option>
        {#each clientNames as nm (nm)}
          <option value={nm}>{nm}</option>
        {/each}
      </select>

      <div class="seg" role="group" aria-label="Filter by action">
        {#each (['all', 'recall', 'remember', 'ground', 'proxy'] as const) as act (act)}
          <button type="button" class:on={actionFilter === act} onclick={() => (actionFilter = act)}>
            {act === 'all' ? 'All' : act}
          </button>
        {/each}
      </div>

      <button
        type="button"
        class="btn-ghost wr-btn"
        disabled={filteredEvents.length === 0}
        data-testid="wire-copy-btn"
        onclick={() => void copyWireJson()}
      >
        {copiedWire ? 'Copied' : 'Copy JSON'}
      </button>
      {#if events.length > 0}
        <button type="button" class="btn-ghost wr-btn" data-testid="wire-clear-btn" onclick={clearWireView}>
          Clear
        </button>
      {:else if clearedAfterTs > 0}
        <button type="button" class="btn-ghost wr-btn" onclick={() => (clearedAfterTs = 0)}>
          Show all
        </button>
      {/if}
    </div>
  </header>

  {#if liveApps.length > 0}
    <div class="live-strip" data-testid="live-wire-clients">
      <span class="xs mut mono">OBSERVED CLIENTS:</span>
      {#each liveApps as app (app.id)}
        <button
          type="button"
          class="live-pill mono xs"
          class:active={clientFilter === app.label}
          in:fly={panelFly({ y: 4, duration: 160 })}
          onclick={() => (clientFilter = clientFilter === app.label ? 'all' : app.label)}
        >
          <span class="ok-dot" aria-hidden="true"></span>
          {app.label}
          <span class="mut">· {app.calls ?? 1} call{(app.calls ?? 1) === 1 ? '' : 's'}</span>
          {#if app.lastTool}<span class="mut">· {app.lastTool}</span>{/if}
          {#if app.lastSeenAt}<span class="mut">· {formatSeenAgoMs(app.lastSeenAt)}</span>{/if}
        </button>
      {/each}
    </div>
  {/if}

  {#if filteredEvents.length === 0}
    <div class="wr-empty">
      <h3>Waiting for live MCP / proxy traffic</h3>
      <p class="mut sm">
        Keep this tab open while prompting Cursor, Claude Code, Codex CLI, Antigravity, or Gemini CLI.
        Every <span class="mono">recall</span>, <span class="mono">remember</span>, <span class="mono">groundedAnswer</span>, or L0 proxy call streams here in real time.
      </p>
      <div class="wr-empty-acts">
        <button type="button" class="btn-pri" onclick={onOpenDocksTab}>
          Verify Active AI Docks →
        </button>
        <button type="button" class="btn-ghost" onclick={onOpenChatTab}>
          Run Local Test Chat
        </button>
      </div>
    </div>
  {:else}
    <div class="wr-list" data-testid="live-wire-events">
      <div class="wr-head xs mut mono">
        <span>TIME</span>
        <span>AI CLIENT</span>
        <span>ACTION</span>
        <span>MEMORY</span>
        <span>SUMMARY</span>
        <span class="right">LATENCY</span>
      </div>

      {#each filteredEvents as ev (ev.id)}
        <div
          class="wr-row"
          in:fly={panelFly({ y: -8, duration: 190 })}
          animate:flip={{ duration: motionDuration(180) }}
        >
          <span class="mono xs mut">{formatSeenAgoMs(ev.at) || 'now'}</span>
          <span class="wr-agent">{ev.agent || 'MCP Agent'}</span>
          <span class="mono xs wr-act" class:ok={ev.action === 'ground'} class:amber={ev.action === 'remember'}>
            {ev.action}
          </span>
          {#if ev.shard}
            <button type="button" class="mem-link xs mono" onclick={() => onOpenMemory(ev.shard)}>
              {prettyMemoryName(ev.shard)}
            </button>
          {:else}
            <span class="xs mut mono">—</span>
          {/if}
          <span class="xs mut wr-sum">
            {ev.summary ? firstLine(ev.summary, 84) : `${ev.count} item(s)${ev.tokensSaved > 0 ? ` · ${ev.tokensSaved} tok saved` : ''}`}
          </span>
          <span class="mono xs mut right num">{ev.latencyMs}ms</span>
        </div>
      {/each}
    </div>
  {/if}
</section>

{#if decisionChain.length > 0}
  <section class="wire-card dc-card" aria-label="Agent Automaton Decision Chain" data-testid="decision-chain-ledger">
    <header class="wr-bar">
      <div class="wr-left">
        <strong>Agent Automaton &amp; Decision Chain</strong>
        <span class="mut xs mono">{decisionChain.length} chained decision{decisionChain.length === 1 ? '' : 's'} · H(C‖P) bound</span>
      </div>
      {#if s.governance?.combinedPolicyHash}
        <span class="xs mono mut">Policy {shortHash(s.governance.combinedPolicyHash, 8, 4)}</span>
      {/if}
    </header>
    <div class="wr-list">
      <div class="dc-head xs mut mono">
        <span>STATE</span>
        <span>KIND</span>
        <span>ACTOR</span>
        <span>BLOCK</span>
        <span>SUMMARY</span>
        <span class="right">RECEIPT</span>
      </div>
      {#each decisionChain.slice(0, 15) as dc (dc.id)}
        <div class="dc-row" data-testid="decision-chain-row">
          <span class="mono xs wr-act" class:ok={dc.automatonState === 'q_accept'} class:bad={dc.automatonState === 'q_reject'}>
            {dc.automatonState}
          </span>
          <span class="mono xs ink2">{dc.kind}</span>
          <span class="mono xs mut">{dc.actor}</span>
          <span class="mono xs mut num">#{dc.blockHeight.toLocaleString()}</span>
          <span class="xs mut wr-sum" title={dc.summary}>{firstLine(dc.summary, 78)}</span>
          <span class="right">
            {#if dc.receiptToken && onInspectReceipt}
              <button type="button" class="mem-link xs mono" onclick={() => onInspectReceipt?.(dc.receiptToken!)}>
                Verify →
              </button>
            {:else if dc.receiptToken}
              <span class="mono xs mut">{shortHash(dc.receiptToken, 8, 4)}</span>
            {:else}
              <span class="mono xs mut">—</span>
            {/if}
          </span>
        </div>
      {/each}
    </div>
  </section>
{/if}

<style>
  .wire-card {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    overflow: hidden;
  }
  .wr-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.65rem;
    padding: 0.7rem 0.95rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .wr-left {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }
  .pulse-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
    animation: nektar-sonar 2.4s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .wr-controls {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.5rem;
  }
  .wr-select {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 5px;
    padding: 0.28rem 0.55rem;
    color: var(--ink);
    font-size: 12px;
    transition: border-color 140ms var(--ease);
  }
  .wr-select:focus {
    border-color: var(--amber);
  }
  .wr-btn {
    padding: 0.24rem 0.6rem;
    font-size: 11.5px;
    border-radius: 5px;
  }
  .wr-btn:disabled {
    opacity: 0.45;
    cursor: default;
  }
  .seg {
    display: inline-flex;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 2px;
  }
  .seg button {
    background: none;
    border: 0;
    padding: 0.2rem 0.55rem;
    border-radius: 4px;
    font-size: 11.5px;
    color: var(--mut);
    cursor: pointer;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .seg button:hover {
    color: var(--ink);
  }
  .seg button:active {
    transform: scale(0.97);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }
  .live-strip {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.45rem;
    padding: 0.55rem 0.95rem;
    border-bottom: 1px solid var(--line);
  }
  .live-pill {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.2rem 0.55rem;
    color: var(--ink);
    cursor: pointer;
    transition: border-color 150ms var(--ease), background-color 150ms var(--ease), transform 110ms var(--ease);
  }
  .live-pill:hover {
    border-color: var(--line2);
  }
  .live-pill:active {
    transform: scale(0.97);
  }
  .live-pill.active {
    border-color: var(--ok);
    background: var(--ok-soft);
  }
  .ok-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--ok);
  }
  .wr-empty {
    padding: 2.2rem 1.4rem;
    text-align: center;
    max-width: 560px;
    margin: 0 auto;
  }
  .wr-empty h3 {
    margin: 0 0 0.4rem;
    font-size: 15.5px;
  }
  .wr-empty p {
    margin: 0 0 1rem;
    line-height: 1.5;
  }
  .wr-empty-acts {
    display: flex;
    justify-content: center;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.44rem 0.88rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    transition: filter 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-pri:hover {
    filter: brightness(1.06);
  }
  .btn-pri:active {
    transform: scale(0.97);
  }
  .btn-ghost {
    background: none;
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.42rem 0.8rem;
    font-size: 12.5px;
    color: var(--ink2);
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-ghost:hover {
    border-color: var(--ink2);
    color: var(--ink);
  }
  .btn-ghost:active {
    transform: scale(0.97);
  }
  .wr-list {
    display: flex;
    flex-direction: column;
  }
  .wr-head,
  .wr-row {
    display: grid;
    grid-template-columns: 76px 135px 84px 150px minmax(160px, 1fr) 72px;
    gap: 0.5rem;
    align-items: center;
    padding: 0.52rem 0.95rem;
    border-bottom: 1px solid var(--line);
  }
  .wr-row {
    transition: background-color 140ms var(--ease);
    animation: nektar-row-flash 850ms var(--ease) 1;
  }
  .wr-row:hover {
    background-color: var(--row-hover);
  }
  .wr-row:last-child {
    border-bottom: 0;
  }
  .wr-agent {
    font-size: 12.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .wr-act {
    font-weight: 600;
  }
  .mem-link {
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    color: var(--amber);
    cursor: pointer;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .wr-sum {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .right {
    text-align: right;
  }
  .dc-card {
    margin-top: 0.9rem;
  }
  .dc-head,
  .dc-row {
    display: grid;
    grid-template-columns: 82px 115px 96px 96px minmax(150px, 1fr) 82px;
    gap: 0.5rem;
    align-items: center;
    padding: 0.5rem 0.95rem;
    border-bottom: 1px solid var(--line);
  }
  .dc-row:last-child {
    border-bottom: 0;
  }
  .dc-row:hover {
    background-color: var(--row-hover);
  }
  .bad {
    color: var(--bad);
  }
  .ink2 {
    color: var(--ink2);
  }
  @media (max-width: 900px) {
    .wr-head,
    .dc-head {
      display: none;
    }
    .wr-row,
    .dc-row {
      grid-template-columns: 1fr auto;
    }
  }
</style>
