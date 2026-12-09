<script lang="ts">
  import { flip } from 'svelte/animate'
  import { slide } from 'svelte/transition'
  import type { DockClient, DockVerifyClientReport, DockVerifyLayer } from '../../lib/types'
  import { operatorFetch } from '../../lib/api'
  import { accordionSlide, motionDuration } from '../../lib/motion'
  import {
    defaultPromptForClient,
    filterDockClients,
    formatSeenAgoMs,
    isDockAttentionState,
    isDockLiveState,
    type DockFilterKind,
    type DockRollupSummary
  } from '../../lib/playground'

  interface Props {
    clients: DockClient[]
    reportsById: Record<string, DockVerifyClientReport>
    summary: DockRollupSummary
    verifyingTarget: string
    listeningClientId: string
    lastVerifiedAt: number
    onVerify: (clientId: string) => Promise<void>
    onStartListening: (clientId: string, label: string, prompt: string) => Promise<void>
    onStopListening: () => void
    onOpenAppsSheet: () => void
    onRefreshDock: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    clients,
    reportsById,
    summary,
    verifyingTarget,
    listeningClientId,
    lastVerifiedAt,
    onVerify,
    onStartListening,
    onStopListening,
    onOpenAppsSheet,
    onRefreshDock,
    onToast
  }: Props = $props()

  let filter = $state<DockFilterKind>('detected')
  let expandedId = $state<string>('')
  let busyApplyId = $state<string>('')

  const visible = $derived(filterDockClients(clients, filter, reportsById))

  function layerFor(c: DockClient, name: DockVerifyLayer['name']): DockVerifyLayer | null {
    const rep = reportsById[c.id]
    if (!rep) return null
    return rep.layers.find((l) => l.name === name) ?? null
  }

  function layerLabel(c: DockClient, name: DockVerifyLayer['name']): { cls: string; text: string; tip: string } {
    // Always reflect fresh SSE live traffic immediately, even over an older cached verify report.
    if (name === 'live' && ((c.calls ?? 0) > 0 || (c.lastSeenAt ?? 0) > 0 || c.health === 'verified')) {
      const seen = formatSeenAgoMs(c.lastSeenAt)
      return {
        cls: 'ok',
        text: seen ? `Live · ${seen}` : 'Live',
        tip: `${c.calls ?? 1} live MCP call(s)${c.lastTool ? ` · latest: ${c.lastTool}` : ''}`
      }
    }
    const l = layerFor(c, name)
    if (l) {
      if (l.status === 'pass') {
        if (name === 'live') {
          const seen = formatSeenAgoMs(c.lastSeenAt)
          return { cls: 'ok', text: seen ? `Live · ${seen}` : 'Live', tip: l.detail }
        }
        if (l.durationMs) return { cls: 'ok', text: `OK · ${l.durationMs}ms`, tip: l.detail }
        return { cls: 'ok', text: 'OK', tip: l.detail }
      }
      if (l.status === 'fail') return { cls: 'err', text: 'Fail', tip: l.detail }
      if (l.status === 'warn') return { cls: 'warn', text: 'Warn', tip: l.detail }
      if (l.status === 'waiting') return { cls: 'mut', text: 'Waiting', tip: l.detail }
      return { cls: 'mut', text: '—', tip: l.detail }
    }
    // Unverified fallback derived honestly from /v1/dock/detect
    if (name === 'config') {
      if (isDockAttentionState(c)) return { cls: 'err', text: c.health === 'disabled' ? 'Disabled' : 'Repair', tip: c.issues?.[0] ?? 'Needs repair' }
      if (c.health === 'skill_only') return { cls: 'warn', text: 'Skill only', tip: c.note ?? 'Import MCP snippet in app' }
      if (c.docked) return { cls: 'ok', text: c.pluginManaged ? 'Plugin' : 'Configured', tip: c.configPath }
      return { cls: 'mut', text: c.detected ? 'Not docked' : '—', tip: c.configPath }
    }
    if (name === 'live') {
      if (isDockLiveState(c)) {
        const seen = formatSeenAgoMs(c.lastSeenAt)
        return { cls: 'ok', text: seen ? `Live · ${seen}` : 'Live', tip: `${c.calls ?? 1} call(s)` }
      }
      if (c.docked && c.requiresRestart) return { cls: 'mut', text: 'Restart app', tip: `Restart ${c.label} to load MCP config` }
      return { cls: 'mut', text: c.docked ? 'Waiting' : '—', tip: 'Click Verify or paste test prompt' }
    }
    return { cls: 'mut', text: 'Run verify', tip: 'Click Verify to execute live transport & hook check' }
  }

  async function applyClient(c: DockClient, uninstall: boolean, actionLabel: string) {
    if (busyApplyId) return
    busyApplyId = c.id
    try {
      const r = await operatorFetch('POST', '/v1/dock/apply', { client: c.id, uninstall }, actionLabel)
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok || j.error) {
        onToast(j.error ?? 'Could not update AI dock', true)
        return
      }
      await onRefreshDock()
      if (!uninstall) {
        await onVerify(c.id)
      }
      onToast(actionLabel)
    } finally {
      busyApplyId = ''
    }
  }
</script>

<section class="docks-card" class:verifying-all={verifyingTarget === 'all'} aria-label="Active AI Docks Verification Matrix">
  {#if verifyingTarget === 'all'}
    <div class="verify-bar" aria-hidden="true"></div>
  {/if}
  <header class="dk-bar">
    <div class="dk-filters" role="tablist" aria-label="Filter AI docks">
      <button type="button" class:on={filter === 'detected'} onclick={() => (filter = 'detected')}>
        Detected ({summary.detected})
      </button>
      <button type="button" class:on={filter === 'attention'} onclick={() => (filter = 'attention')}>
        Needs attention ({summary.needsAttention})
      </button>
      <button type="button" class:on={filter === 'live'} onclick={() => (filter = 'live')}>
        Live ({summary.live})
      </button>
      <button type="button" class:on={filter === 'all'} onclick={() => (filter = 'all')}>
        All ({summary.total})
      </button>
    </div>

    <div class="dk-actions">
      {#if lastVerifiedAt > 0}
        <span class="mut xs mono">Checked {formatSeenAgoMs(lastVerifiedAt) || 'just now'}</span>
      {/if}
      <button type="button" class="btn-ghost" onclick={onOpenAppsSheet}>
        Manual / Proxy config
      </button>
      <button
        type="button"
        class="btn-pri"
        disabled={verifyingTarget !== ''}
        onclick={() => void onVerify('all')}
      >
        {verifyingTarget === 'all' ? 'Verifying…' : 'Verify all docked'}
      </button>
    </div>
  </header>

  {#if listeningClientId}
    {@const listeningClient = clients.find((x) => x.id === listeningClientId)}
    <div class="listen-banner" data-testid="dock-listen-banner" transition:slide={accordionSlide(190)}>
      <div class="lb-left">
        <span class="pulse-dot" aria-hidden="true"></span>
        <span>
          Listening for <strong>{listeningClient?.label ?? listeningClientId}</strong> via live SSE — paste the copied prompt into {listeningClient?.label ?? 'your AI app'} and watch it flip to <strong>Live</strong> automatically.
        </span>
      </div>
      <button type="button" class="link-act" onclick={onStopListening}>Stop listening</button>
    </div>
  {/if}

  <div class="dk-table-wrap">
    <div class="dk-head xs mut mono">
      <span>AI APP</span>
      <span>CONFIG</span>
      <span>TRANSPORT</span>
      <span>HOOKS</span>
      <span>LIVE TRAFFIC</span>
      <span class="right">ACTIONS</span>
    </div>

    {#each visible as c (c.id)}
      {@const rep = reportsById[c.id]}
      {@const cfg = layerLabel(c, 'config')}
      {@const tr = layerLabel(c, 'transport')}
      {@const hk = layerLabel(c, 'hooks')}
      {@const lv = layerLabel(c, 'live')}
      {@const warn = isDockAttentionState(c, rep)}
      {@const live = isDockLiveState(c, rep)}
      {@const expanded = expandedId === c.id}
      {@const isListening = listeningClientId === c.id}
      {@const isVerifyingRow = verifyingTarget === c.id}
      {@const promptText = rep?.verifyPrompt ?? defaultPromptForClient(c.label)}

      <div
        class="dk-row"
        class:warn
        class:listening={isListening}
        class:verifying-row={isVerifyingRow}
        data-testid={`dock-row-${c.id}`}
        animate:flip={{ duration: motionDuration(200) }}
      >
        {#if isVerifyingRow}
          <div class="verify-bar" aria-hidden="true"></div>
        {/if}
        <div class="dk-main">
          <button
            type="button"
            class="dk-app-btn"
            aria-expanded={expanded}
            onclick={() => (expandedId = expanded ? '' : c.id)}
          >
            <span class="exp-caret mut" class:open={expanded}>▸</span>
            <span class="c-dot" class:ok={live && !warn} class:warn class:cfg={c.docked && !live && !warn}></span>
            <span class="app-meta">
              <strong class="app-name">{c.label}</strong>
              <span class="xs mut mono">{c.tierLabel}</span>
            </span>
          </button>

          <span class={`cell mono xs ${cfg.cls}`} title={cfg.tip}>{cfg.text}</span>
          <span class={`cell mono xs ${tr.cls}`} title={tr.tip}>{tr.text}</span>
          <span class={`cell mono xs ${hk.cls}`} title={hk.tip}>{hk.text}</span>
          <span class={`cell mono xs ${lv.cls}`} title={lv.tip}>
            {lv.text}{#if (c.calls ?? 0) > 0} ({c.calls}){/if}
          </span>

          <div class="dk-row-acts">
            <button
              type="button"
              class="btn-sm"
              disabled={verifyingTarget !== ''}
              onclick={() => void onVerify(c.id)}
            >
              {isVerifyingRow ? 'Verifying…' : 'Verify'}
            </button>

            {#if warn && c.oneClick}
              <button
                type="button"
                class="btn-sm warn-btn"
                disabled={busyApplyId !== ''}
                onclick={() => void applyClient(c, false, `Repaired ${c.label}`)}
              >
                {busyApplyId === c.id ? '…' : 'Repair'}
              </button>
            {:else if !c.docked && c.oneClick}
              <button
                type="button"
                class="btn-sm pri-btn"
                disabled={busyApplyId !== ''}
                onclick={() => void applyClient(c, false, `Connected ${c.label}`)}
              >
                {busyApplyId === c.id ? '…' : 'Connect'}
              </button>
            {/if}

            {#if c.docked || c.health === 'skill_only'}
              <button
                type="button"
                class="btn-sm"
                onclick={() => void onStartListening(c.id, c.label, promptText)}
              >
                {isListening ? 'Listening…' : 'Copy prompt'}
              </button>
            {/if}
          </div>
        </div>

        {#if expanded}
          <div class="dk-detail" transition:slide={accordionSlide(190)}>
            <div class="dd-grid xs">
              <div>
                <span class="mut">Config path:</span>
                <code class="mono">{c.configPath || 'Manual / HTTP MCP'}</code>
              </div>
              {#if c.configuredExe}
                <div>
                  <span class="mut">Executable:</span>
                  <code class="mono">{c.configuredExe}</code>
                </div>
              {/if}
              {#if c.lastTool}
                <div>
                  <span class="mut">Latest live tool:</span>
                  <code class="mono">{c.lastTool}</code>
                </div>
              {/if}
            </div>

            {#if c.issues && c.issues.length > 0}
              <div class="dd-issues">
                {#each c.issues as iss, i (i)}
                  <p class="xs amber">⚠ {iss}</p>
                {/each}
              </div>
            {/if}

            {#if rep}
              <div class="dd-layers">
                {#each rep.layers as layer (layer.name)}
                  <div class="dl-item xs">
                    <span class="mono dl-name">{layer.name}</span>
                    <span class={`mono dl-st ${layer.status === 'pass' ? 'ok' : layer.status === 'fail' ? 'err' : layer.status === 'warn' ? 'amber' : 'mut'}`}>
                      {layer.status.toUpperCase()}
                    </span>
                    <span class="mut">{layer.detail}</span>
                  </div>
                  {#if layer.output}
                    <pre class="dl-out mono xs">{layer.output}</pre>
                  {/if}
                {/each}
              </div>
            {/if}

            <div class="dd-foot">
              <span class="xs mut">
                {#if c.docked && c.requiresRestart && !live}
                  Tip: GUI/IDE apps load MCP changes on restart — restart {c.label}, then paste the verification prompt.
                {:else}
                  Test prompt: <code class="mono">{promptText}</code>
                {/if}
              </span>
              {#if c.docked && c.oneClick}
                <button
                  type="button"
                  class="link-act"
                  disabled={busyApplyId !== ''}
                  onclick={() => void applyClient(c, true, `Disconnected ${c.label}`)}
                >
                  Disconnect
                </button>
              {/if}
            </div>
          </div>
        {/if}
      </div>
    {:else}
      <div class="dk-empty mut sm">
        No AI apps match this filter. Switch to <strong>All ({summary.total})</strong> to see every supported client.
      </div>
    {/each}
  </div>
</section>

<style>
  .docks-card {
    position: relative;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    overflow: hidden;
  }
  .verify-bar {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    height: 2px;
    overflow: hidden;
    background: var(--amber-soft);
    z-index: 2;
    pointer-events: none;
  }
  .verify-bar::after {
    content: '';
    display: block;
    width: 38%;
    height: 100%;
    background: linear-gradient(90deg, transparent, var(--amber), transparent);
    animation: nektar-bar-sweep 1.25s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .dk-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.65rem;
    padding: 0.7rem 0.95rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .dk-filters {
    display: inline-flex;
    flex-wrap: wrap;
    gap: 0.3rem;
  }
  .dk-filters button {
    background: none;
    border: 1px solid transparent;
    border-radius: 5px;
    padding: 0.28rem 0.62rem;
    font-size: 12px;
    color: var(--mut);
    cursor: pointer;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .dk-filters button:hover {
    color: var(--ink);
  }
  .dk-filters button:active {
    transform: scale(0.97);
  }
  .dk-filters button.on {
    background: var(--surf);
    border-color: var(--line);
    color: var(--ink);
    font-weight: 600;
  }
  .dk-actions {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.55rem;
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.4rem 0.85rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    transition: filter 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-pri:hover:not(:disabled) {
    filter: brightness(1.06);
  }
  .btn-pri:active:not(:disabled) {
    transform: scale(0.97);
  }
  .btn-pri:disabled {
    opacity: 0.55;
    cursor: default;
  }
  .btn-ghost {
    background: none;
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.38rem 0.72rem;
    font-size: 12px;
    color: var(--ink2);
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-ghost:hover {
    color: var(--ink);
    border-color: var(--ink2);
  }
  .btn-ghost:active {
    transform: scale(0.97);
  }
  .listen-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.8rem;
    padding: 0.6rem 0.95rem;
    background: var(--ok-soft);
    border-bottom: 1px solid var(--ok-line);
    font-size: 12.5px;
  }
  .lb-left {
    display: flex;
    align-items: center;
    gap: 0.55rem;
  }
  .pulse-dot {
    width: 8px;
    height: 8px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
    animation: nektar-sonar 1.8s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .dk-table-wrap {
    display: flex;
    flex-direction: column;
  }
  .dk-head {
    display: grid;
    grid-template-columns: minmax(190px, 1.5fr) 115px 125px 115px 135px minmax(180px, 1fr);
    gap: 0.5rem;
    padding: 0.5rem 0.95rem;
    border-bottom: 1px solid var(--line);
    letter-spacing: 0.05em;
  }
  .dk-head .right {
    text-align: right;
  }
  .dk-row {
    position: relative;
    border-bottom: 1px solid var(--line);
    transition: background-color 220ms var(--ease);
  }
  .dk-row:last-child {
    border-bottom: 0;
  }
  .dk-row:hover {
    background: var(--row-hover);
  }
  .dk-row.warn {
    background: var(--amber-soft);
  }
  .dk-row.listening {
    background: var(--ok-soft);
  }
  .dk-main {
    display: grid;
    grid-template-columns: minmax(190px, 1.5fr) 115px 125px 115px 135px minmax(180px, 1fr);
    gap: 0.5rem;
    align-items: center;
    padding: 0.58rem 0.95rem;
  }
  .dk-app-btn {
    background: none;
    border: 0;
    padding: 0;
    display: flex;
    align-items: center;
    gap: 0.48rem;
    text-align: left;
    cursor: pointer;
    min-width: 0;
  }
  .exp-caret {
    display: inline-block;
    font-size: 11px;
    width: 11px;
    flex-shrink: 0;
    transform-origin: center;
    transition: transform 170ms var(--ease), color 140ms var(--ease);
  }
  .exp-caret.open {
    transform: rotate(90deg);
    color: var(--ink);
  }
  .c-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut);
    opacity: 0.45;
    flex-shrink: 0;
    transition: background-color 200ms var(--ease), opacity 200ms var(--ease);
  }
  .c-dot.ok {
    background: var(--ok);
    opacity: 1;
    animation: nektar-sonar 3s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .c-dot.cfg {
    background: var(--ink2);
    opacity: 0.85;
  }
  .c-dot.warn {
    background: var(--amber);
    opacity: 1;
  }
  .app-meta {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .app-name {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
  }
  .cell {
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
    transition: color 180ms var(--ease);
  }
  .cell.err {
    color: var(--bad);
    font-weight: 600;
  }
  .cell.warn {
    color: var(--amber);
    font-weight: 600;
  }
  .dk-row-acts {
    display: flex;
    justify-content: flex-end;
    flex-wrap: wrap;
    gap: 0.35rem;
  }
  .btn-sm {
    background: var(--surf2);
    border: 1px solid var(--line2);
    border-radius: 5px;
    padding: 0.24rem 0.54rem;
    font-size: 11.5px;
    color: var(--ink);
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), background-color 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-sm:hover:not(:disabled) {
    border-color: var(--ink2);
  }
  .btn-sm:active:not(:disabled) {
    transform: scale(0.96);
  }
  .btn-sm:disabled {
    opacity: 0.5;
    cursor: default;
  }
  .btn-sm.pri-btn {
    background: var(--amber);
    border-color: var(--amber);
    color: var(--on-amber);
    font-weight: 600;
  }
  .btn-sm.warn-btn {
    border-color: var(--amber);
    color: var(--amber);
    font-weight: 600;
  }
  .dk-detail {
    padding: 0.65rem 0.95rem 0.85rem 2.3rem;
    border-top: 1px dashed var(--line);
    background: var(--surf2);
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
  }
  .dd-grid {
    display: flex;
    flex-wrap: wrap;
    gap: 0.4rem 1.2rem;
  }
  .dd-issues p {
    margin: 0.15rem 0;
  }
  .dd-layers {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .dl-item {
    display: grid;
    grid-template-columns: 78px 64px minmax(0, 1fr);
    gap: 0.5rem;
    align-items: baseline;
  }
  .dl-name {
    color: var(--ink);
    font-weight: 600;
  }
  .dl-st.err {
    color: var(--bad);
  }
  .dl-out {
    margin: 0.1rem 0 0.25rem;
    padding: 0.4rem 0.6rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 5px;
    white-space: pre-wrap;
    word-break: break-word;
  }
  .dd-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding-top: 0.35rem;
    border-top: 1px solid var(--line);
  }
  .link-act {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12px;
    cursor: pointer;
  }
  .link-act:hover {
    color: var(--ink);
  }
  .dk-empty {
    padding: 1.5rem;
    text-align: center;
  }
  @media (max-width: 960px) {
    .dk-head {
      display: none;
    }
    .dk-main {
      grid-template-columns: 1fr 1fr;
    }
    .dk-app-btn {
      grid-column: 1 / -1;
    }
    .dk-row-acts {
      grid-column: 1 / -1;
      justify-content: flex-start;
    }
  }
</style>
