<script lang="ts">
  import type { DockClient, XRayEvent } from '../lib/types'
  import { operatorFetch } from '../lib/api'
  import { prettyMemoryName } from '../lib/format'
  import { formatSeenAgoMs, isDockLiveState } from '../lib/playground'

  interface Props {
    clients: DockClient[]
    latestEvent?: XRayEvent | null
    onOpenAppsSheet: () => void
    onOpenPlaygroundDocks: () => void
    onOpenLiveWire?: () => void
    onRefreshDock: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    clients,
    latestEvent = null,
    onOpenAppsSheet,
    onOpenPlaygroundDocks,
    onOpenLiveWire,
    onRefreshDock,
    onToast
  }: Props = $props()

  function actionVerb(act: XRayEvent['action']): string {
    if (act === 'remember') return 'saved'
    if (act === 'ground') return 'cited'
    if (act === 'proxy') return 'proxied'
    return 'recalled'
  }

  const PRIORITY_ORDER = ['claude', 'codex', 'openclaw', 'hermes', 'cursor', 'gemini', 'goose', 'cline', 'windsurf']

  let busyId = $state('')

  function priorityRank(id: string): number {
    const idx = PRIORITY_ORDER.indexOf(id)
    return idx === -1 ? 99 : idx
  }

  const allRelevant = $derived.by(() => {
    const relevant = clients.filter((c) => c.docked || c.detected || c.health === 'verified' || c.health === 'skill_only')
    return relevant.slice().sort((a, b) => {
      const aLive = isDockLiveState(a) ? 0 : a.docked ? 1 : 2
      const bLive = isDockLiveState(b) ? 0 : b.docked ? 1 : 2
      if (aLive !== bLive) return aLive - bLive
      return priorityRank(a.id) - priorityRank(b.id)
    })
  })
  const featured = $derived(allRelevant.slice(0, 4))
  const overflowCount = $derived(Math.max(0, allRelevant.length - featured.length))

  const liveCount = $derived(clients.filter((c) => isDockLiveState(c)).length)
  const dockedCount = $derived(clients.filter((c) => c.docked || c.health === 'verified').length)

  async function quickConnect(c: DockClient) {
    if (busyId) return
    busyId = c.id
    try {
      const r = await operatorFetch('POST', '/v1/dock/apply', { client: c.id, uninstall: false }, `Connect ${c.label}`)
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok || j.error) {
        onToast(j.error ?? `Could not connect ${c.label}`, true)
        return
      }
      await onRefreshDock()
      onToast(`Connected ${c.label} to Nektar`)
    } finally {
      busyId = ''
    }
  }

  function agentStatusText(c: DockClient): string {
    if (isDockLiveState(c)) {
      const ago = formatSeenAgoMs(c.lastSeenAt)
      if (c.lastTool && ago) return `${c.lastTool} · ${ago}`
      if (ago) return `live · ${ago}`
      return 'live'
    }
    if (c.health === 'needs_repair') return 'needs repair'
    if (c.docked && c.requiresRestart) return 'restart app'
    if (c.docked) return 'ready'
    return 'detected'
  }
</script>

<section class="agent-strip" aria-label="Connected AI agents" data-testid="agent-status-strip">
  <div class="as-left">
    <span class="as-label">Agents</span>
    {#if featured.length === 0}
      <span class="as-empty">Connect Claude Code, Codex, OpenClaw, or Hermes so they share this memory automatically.</span>
    {:else}
      <div class="as-items">
        {#each featured as c (c.id)}
          {@const isLive = isDockLiveState(c)}
          {@const needsFix = c.health === 'needs_repair' || c.health === 'disabled'}
          {#if !c.docked && c.oneClick}
            <button
              type="button"
              class="as-item connect"
              disabled={busyId !== ''}
              data-testid={`agent-strip-connect-${c.id}`}
              onclick={() => void quickConnect(c)}
              title={`Connect ${c.label} to Nektar`}
            >
              <span class="as-dot idle" aria-hidden="true"></span>
              <span class="as-name">{c.label}</span>
              <span class="as-cta">{busyId === c.id ? 'Connecting…' : 'Connect'}</span>
            </button>
          {:else}
            <button
              type="button"
              class="as-item"
              class:is-live={isLive && !needsFix}
              class:is-warn={needsFix}
              data-testid={`agent-strip-item-${c.id}`}
              onclick={onOpenPlaygroundDocks}
              title={`Inspect ${c.label} connection & live MCP traffic`}
            >
              <span class="as-dot" class:live={isLive && !needsFix} class:warn={needsFix} class:ready={c.docked && !isLive && !needsFix} aria-hidden="true"></span>
              <span class="as-name">{c.label}</span>
              <span class="as-meta">{agentStatusText(c)}</span>
            </button>
          {/if}
        {/each}
        {#if overflowCount > 0}
          <button type="button" class="as-more" onclick={onOpenAppsSheet} title="View all connected AI agents">
            +{overflowCount} more
          </button>
        {/if}
      </div>
    {/if}
  </div>

  <div class="as-right">
    {#if latestEvent}
      <button
        type="button"
        class="as-pulse"
        data-testid="agent-handoff-pulse"
        onclick={() => (onOpenLiveWire ?? onOpenPlaygroundDocks)()}
        title="Inspect live MCP traffic in Playground Live Wire"
      >
        <span class="as-pulse-dot" aria-hidden="true"></span>
        <span class="as-pulse-txt">
          <strong>{latestEvent.agent || 'Agent'}</strong>
          {actionVerb(latestEvent.action)}
          {#if latestEvent.shard}
            <span class="as-pulse-sh">{prettyMemoryName(latestEvent.shard)}</span>
          {/if}
          {#if latestEvent.at}
            · {formatSeenAgoMs(latestEvent.at) || 'now'}
          {/if}
        </span>
      </button>
    {/if}
    {#if dockedCount > 0}
      <button type="button" class="as-link as-verify" onclick={onOpenPlaygroundDocks}>
        {liveCount > 0 ? `${liveCount} live` : `${dockedCount} ready`} · Verify →
      </button>
    {/if}
    <button type="button" class="as-link primary" onclick={onOpenAppsSheet}>
      {featured.length === 0 ? 'Connect agents' : 'Manage'}
    </button>
  </div>
</section>

<style>
  .agent-strip {
    max-width: 1180px;
    margin: 0 auto;
    padding: 0.55rem 1.4rem;
    border-bottom: 1px solid var(--line);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.9rem;
    font-size: var(--text-sm);
  }
  .as-left {
    display: flex;
    align-items: center;
    gap: 0.7rem;
    min-width: 0;
    flex: 1;
  }
  .as-label {
    color: var(--mut);
    font-weight: 600;
    white-space: nowrap;
    flex-shrink: 0;
  }
  .as-empty {
    color: var(--mut);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .as-items {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    overflow-x: auto;
    scrollbar-width: none;
    min-width: 0;
  }
  .as-items::-webkit-scrollbar {
    display: none;
  }
  .as-item {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    padding: 0.24rem 0.6rem;
    border-radius: 7px;
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--ink2);
    font-size: 13px;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .as-item:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .as-item.is-live {
    border-color: var(--ok-line);
  }
  .as-item.is-warn {
    border-color: var(--amber-line);
  }
  .as-item.connect {
    border-style: dashed;
  }
  .as-item.connect:hover {
    border-color: var(--amber);
  }
  .as-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .as-dot.live {
    background: var(--ok);
  }
  .as-dot.ready {
    background: var(--amber);
  }
  .as-dot.warn {
    background: var(--bad);
  }
  .as-name {
    font-weight: 600;
    color: var(--ink);
  }
  .as-meta {
    color: var(--mut);
    font-size: 12.5px;
    font-variant-numeric: tabular-nums;
  }
  .as-cta {
    color: var(--amber);
    font-weight: 600;
    font-size: 12.5px;
  }
  .as-right {
    display: flex;
    align-items: center;
    gap: 0.75rem;
    flex-shrink: 0;
  }
  .as-link {
    background: none;
    border: 0;
    padding: 0.15rem 0;
    color: var(--mut);
    font-size: 13px;
    cursor: pointer;
    white-space: nowrap;
    transition: color 140ms var(--ease);
  }
  .as-link:hover {
    color: var(--ink);
  }
  .as-more {
    background: transparent;
    border: 1px dashed var(--line2);
    border-radius: 7px;
    padding: 0.24rem 0.55rem;
    color: var(--mut);
    font-size: 12.5px;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .as-more:hover {
    color: var(--ink);
    border-color: var(--amber);
  }
  .as-link.primary {
    color: var(--amber);
    font-weight: 600;
  }
  .as-pulse {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    max-width: 300px;
    padding: 0.22rem 0.55rem;
    border-radius: 7px;
    border: 1px solid var(--ok-line);
    background: var(--ok-soft);
    color: var(--ink2);
    font-size: 12px;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .as-pulse:hover {
    border-color: var(--ok);
    color: var(--ink);
  }
  .as-pulse-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
  }
  .as-pulse-txt {
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .as-pulse-txt strong {
    color: var(--ink);
    font-weight: 600;
  }
  .as-pulse-sh {
    color: var(--ok-ink);
  }
  @media (max-width: 1040px) {
    .as-pulse {
      display: none;
    }
  }
  @media (max-width: 720px) {
    .agent-strip {
      padding: 0.5rem 1rem;
      gap: 0.55rem;
      flex-wrap: wrap;
    }
    .as-left {
      flex: 1 1 100%;
    }
    .as-items {
      flex-wrap: wrap;
      overflow-x: visible;
    }
    .as-right {
      width: 100%;
      justify-content: flex-end;
    }
    .as-label,
    .as-verify {
      display: none;
    }
  }
</style>
