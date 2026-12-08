<script lang="ts">
  import type { HubDepthEntry } from '../lib/types'

  interface Props {
    hubDepth: HubDepthEntry[]
    selectedHub: string
    onSelectHub: (url: string) => void
    onOpenAddHub: () => void
  }

  let { hubDepth, selectedHub, onSelectHub, onOpenAddHub }: Props = $props()

  const maxHubTotal = $derived(
    Math.max(1, ...hubDepth.map((h) => h.offersCount + h.requestsCount + h.toolsCount))
  )
</script>

<div class="depth-panel" aria-label="Hub supply and demand">
  <div class="dp-head">
    <div class="dp-title">
      <h3>Hub Supply &amp; Demand</h3>
      <span class="mut xs">Click a hub to filter the Order Book above</span>
    </div>
    <div class="dp-acts">
      {#if selectedHub !== 'all'}
        <button type="button" class="link-btn amber xs" onclick={() => onSelectHub('all')}>
          Reset filter
        </button>
      {/if}
      <button type="button" class="row-act" onclick={onOpenAddHub}>+ Add hub</button>
    </div>
  </div>

  <div class="depth-legend xs mut">
    <span><i class="leg-sw ask"></i> Offers (Asks)</span>
    <span><i class="leg-sw bid"></i> Requests (Bids)</span>
  </div>

  <div class="hub-depth-list" role="list" aria-label="Connected hubs supply and demand">
    {#each hubDepth as h (h.url)}
      {@const selected = selectedHub === h.url}
      {@const askPct = Math.round((h.offersCount / maxHubTotal) * 100)}
      {@const bidPct = Math.round((h.requestsCount / maxHubTotal) * 100)}
      <button
        type="button"
        class="hub-depth-row"
        class:selected
        aria-pressed={selected}
        onclick={() => onSelectHub(selected ? 'all' : h.url)}
      >
        <div class="hdr-top">
          <span class="hdr-name">
            <span class="conn-dot" class:ok={h.connected}></span>
            {h.name}
          </span>
          <span class="mono xs mut num">
            {h.minPriceSats > 0 ? `${h.minPriceSats}–${h.maxPriceSats}s` : 'Relay'} · {h.latencyMs}ms
          </span>
        </div>
        <div class="depth-bars" aria-hidden="true">
          <div class="db-ask" style={`width: ${Math.max(h.offersCount > 0 ? 12 : 0, askPct)}%`}></div>
          <div class="db-bid" style={`width: ${Math.max(h.requestsCount > 0 ? 12 : 0, bidPct)}%`}></div>
        </div>
        <div class="hdr-sub xs mono num">
          <span class="amber">{h.offersCount} {h.offersCount === 1 ? 'ask' : 'asks'}</span>
          <span class="ok">{h.requestsCount} {h.requestsCount === 1 ? 'bid' : 'bids'}</span>
          {#if h.toolsCount > 0}
            <span class="mut">{h.toolsCount} {h.toolsCount === 1 ? 'tool' : 'tools'}</span>
          {/if}
        </div>
      </button>
    {:else}
      <div class="empty-sm">No hubs connected. Click + Add hub to pull network quotes.</div>
    {/each}
  </div>
</div>

<style>
  .depth-panel {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .dp-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.72rem 0.9rem;
    border-bottom: 1px solid var(--line);
    flex-wrap: wrap;
  }
  .dp-title {
    display: flex;
    flex-direction: column;
    gap: 0.1rem;
  }
  .dp-title h3 {
    margin: 0;
    font-size: 14.5px;
    font-weight: 600;
    letter-spacing: -0.015em;
    color: var(--ink);
  }
  .dp-acts {
    display: flex;
    align-items: center;
    gap: 0.55rem;
  }
  .depth-legend {
    display: flex;
    align-items: center;
    gap: 1rem;
    padding: 0.52rem 0.9rem 0.15rem;
  }
  .leg-sw {
    display: inline-block;
    width: 8px;
    height: 8px;
    border-radius: 2px;
    margin-right: 0.25rem;
    vertical-align: -1px;
  }
  .leg-sw.ask {
    background: var(--amber);
  }
  .leg-sw.bid {
    background: var(--ok);
  }
  .hub-depth-list {
    display: flex;
    flex-direction: column;
    padding: 0.45rem 0.55rem 0.65rem;
    gap: 0.35rem;
  }
  .hub-depth-row {
    width: 100%;
    text-align: left;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 8px;
    padding: 0.52rem 0.6rem;
    color: inherit;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.32rem;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .hub-depth-row:hover {
    background: var(--bg-deep);
  }
  .hub-depth-row.selected {
    background: var(--bg-deep);
    border-color: var(--amber);
  }
  .hdr-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.4rem;
  }
  .hdr-name {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .conn-dot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .conn-dot.ok {
    background: var(--ok);
  }
  .depth-bars {
    height: 6px;
    background: var(--bg-deep);
    border-radius: 99px;
    overflow: hidden;
    display: flex;
    gap: 2px;
  }
  .db-ask {
    height: 100%;
    background: var(--amber);
    border-radius: 99px;
  }
  .db-bid {
    height: 100%;
    background: var(--ok);
    border-radius: 99px;
  }
  .hdr-sub {
    display: flex;
    align-items: center;
    gap: 0.65rem;
  }
  .row-act {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink2);
    padding: 0.24rem 0.56rem;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .row-act:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    cursor: pointer;
  }
  .link-btn.amber {
    color: var(--amber);
  }
  .empty-sm {
    padding: 1.5rem 0.9rem;
    text-align: center;
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .xs {
    font-size: 11.5px;
  }
  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  .mut {
    color: var(--mut);
  }
</style>
