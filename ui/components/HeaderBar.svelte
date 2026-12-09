<script lang="ts">
  import type { Brc100WalletState, StageLens, UtilitySheet } from '../lib/types'
  import { fmtCompactSats } from '../lib/format'
  import type { ResolvedTheme } from '../lib/theme'

  interface Props {
    lens: StageLens
    sheet: UtilitySheet
    marketEnabled: boolean
    live: boolean
    liveAgentCount?: number
    undockedCount: number
    brc100?: Brc100WalletState
    brcBusy?: boolean
    theme: ResolvedTheme
    onToggleTheme: () => void
    onToggleBrc100: () => void
    onSelectLens: (next: StageLens) => void
    onToggleSheet: (next: UtilitySheet) => void
    onOpenPalette: () => void
  }

  let {
    lens,
    sheet,
    marketEnabled,
    live,
    liveAgentCount = 0,
    undockedCount,
    brc100,
    brcBusy = false,
    theme,
    onToggleTheme,
    onToggleBrc100,
    onSelectLens,
    onToggleSheet,
    onOpenPalette
  }: Props = $props()

  const walletConnected = $derived(Boolean(brc100?.connected))
  const networkMatched = $derived(Boolean(brc100?.connected && brc100?.networkMatched))
  const readOnlySats = $derived(brc100?.readOnlySats ?? 0)
  const brcTitle = $derived.by(() => {
    if (walletConnected && networkMatched) {
      return `Wallet connected (${brc100?.provider ?? 'BSV Desktop'} · ${fmtCompactSats(readOnlySats)}s). Click to disconnect`
    }
    if (walletConnected) {
      return 'Wallet network mismatch. Click to disconnect'
    }
    return 'Wallet disconnected. Click to connect for paid packs and sealing'
  })

  const tabs = $derived.by<Array<{ id: StageLens; label: string }>>(() => {
    const base: Array<{ id: StageLens; label: string }> = [
      { id: 'playground', label: 'Playground' },
      { id: 'memories', label: 'Memories' }
    ]
    if (marketEnabled) base.push({ id: 'market', label: 'Market' })
    base.push({ id: 'verify', label: 'Verify' })
    return base
  })
</script>

<header class="hdr">
  <div class="hdr-inner">
    <button type="button" class="brand" onclick={() => onSelectLens('memories')} aria-label="Nektar">
      <svg viewBox="0 0 400 400" width="24" height="24" class="logo" aria-hidden="true">
        <rect width="400" height="400" fill="#221e1d" rx="88" />
        <path
          fill="#f7991b"
          d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"
        />
        <circle cx="307" cy="78" r="38" fill="#f7991b" />
        <ellipse cx="163" cy="190" rx="20" ry="21" fill="#221e1d" />
        <ellipse cx="231" cy="190" rx="20" ry="21" fill="#221e1d" />
        <path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#221e1d" stroke-width="24" stroke-linecap="round" />
      </svg>
      <span class="wordmark">nektar</span>
      {#if !live}
        <span class="offline-label" title="Reconnecting…">offline</span>
      {/if}
    </button>

    <nav class="primary-nav" aria-label="Workspace">
      {#each tabs as tab (tab.id)}
        {@const active = lens === tab.id}
        <button
          type="button"
          class="nav-tab"
          class:active
          aria-current={active ? 'page' : undefined}
          onclick={() => onSelectLens(tab.id)}
        >
          {tab.label}
        </button>
      {/each}
    </nav>

    <div class="utils">
      <button
        type="button"
        class="brc-orb-btn"
        class:connected={walletConnected && networkMatched}
        class:mismatch={walletConnected && !networkMatched}
        class:busy={brcBusy}
        disabled={brcBusy}
        onclick={onToggleBrc100}
        aria-pressed={walletConnected}
        aria-label={brcTitle}
        title={brcTitle}
      >
        <span class="brc-orb" aria-hidden="true"></span>
      </button>

      <button
        type="button"
        class="ico-btn"
        class:on={lens === 'metrics'}
        onclick={() => onSelectLens(lens === 'metrics' ? 'memories' : 'metrics')}
        aria-pressed={lens === 'metrics'}
        aria-label="Metrics & telemetry"
        title="Metrics & telemetry"
      >
        <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
          <path d="M5.5 19v-5.5M12 19V5M18.5 19v-9" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" />
        </svg>
      </button>

      <button
        type="button"
        class="agents-btn"
        class:on={sheet === 'apps'}
        onclick={() => onToggleSheet(sheet === 'apps' ? 'none' : 'apps')}
        aria-label="Connected agents"
        title={undockedCount > 0 ? `Connected AI agents (${undockedCount} ready to connect)` : 'Connected AI agents'}
        data-testid="header-agents-btn"
      >
        <span class="ag-dot" class:live={liveAgentCount > 0} class:pending={liveAgentCount === 0 && undockedCount > 0} aria-hidden="true"></span>
        <span>Agents</span>
        {#if liveAgentCount > 0}
          <span class="ag-count">{liveAgentCount}</span>
        {:else if undockedCount > 0}
          <span class="ag-count pending">+{undockedCount}</span>
        {/if}
      </button>

      <button
        type="button"
        class="ico-btn"
        class:on={sheet === 'settings'}
        onclick={() => onToggleSheet(sheet === 'settings' ? 'none' : 'settings')}
        aria-label="Settings"
        title="Settings"
      >
        <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
          <path d="M4 6.5h4M12 6.5h8M4 12h10M18 12h2M4 17.5h6M14 17.5h6" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
          <circle cx="10" cy="6.5" r="2" fill="none" stroke="currentColor" stroke-width="1.7" />
          <circle cx="16" cy="12" r="2" fill="none" stroke="currentColor" stroke-width="1.7" />
          <circle cx="12" cy="17.5" r="2" fill="none" stroke="currentColor" stroke-width="1.7" />
        </svg>
      </button>

      <button
        type="button"
        class="ico-btn"
        onclick={onToggleTheme}
        aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
        title={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
      >
        {#if theme === 'dark'}
          <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
            <circle cx="12" cy="12" r="4" fill="none" stroke="currentColor" stroke-width="1.7" />
            <path d="M12 2.5v2.2M12 19.3v2.2M4.93 4.93l1.56 1.56M17.51 17.51l1.56 1.56M2.5 12h2.2M19.3 12h2.2M4.93 19.07l1.56-1.56M17.51 6.49l1.56-1.56" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
          </svg>
        {:else}
          <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
            <path d="M20.2 14.4A8.3 8.3 0 0 1 9.6 3.8a8.5 8.5 0 1 0 10.6 10.6Z" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linejoin="round" />
          </svg>
        {/if}
      </button>

      <button type="button" class="kbd-btn mono" onclick={onOpenPalette} aria-label="Quick jump" title="Quick jump (Ctrl+K)">
        ⌘K
      </button>
    </div>
  </div>
</header>

<style>
  .hdr {
    position: sticky;
    top: 0;
    z-index: 40;
    background: var(--header-bg);
    backdrop-filter: blur(12px);
    border-bottom: 1px solid var(--line);
  }
  .hdr-inner {
    max-width: 1180px;
    margin: 0 auto;
    height: 56px;
    padding: 0 1.4rem;
    display: grid;
    grid-template-columns: auto minmax(0, 1fr) auto;
    align-items: center;
    gap: 1.25rem;
  }

  .brand {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    background: none;
    border: 0;
    padding: 0.2rem 0;
    color: var(--ink);
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: opacity 140ms var(--ease);
  }
  .brand:hover {
    opacity: 0.85;
  }
  .logo {
    border-radius: 6px;
    flex-shrink: 0;
  }
  .wordmark {
    font-size: 17px;
    font-weight: 700;
    letter-spacing: -0.03em;
  }
  .offline-label {
    font-size: 11px;
    color: var(--bad);
    font-weight: 600;
    letter-spacing: 0.02em;
  }

  .primary-nav {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.4rem;
    min-width: 0;
  }

  .nav-tab {
    position: relative;
    display: inline-flex;
    align-items: center;
    height: 56px;
    padding: 0 0.9rem;
    background: none;
    border: 0;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    letter-spacing: -0.01em;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: color 150ms var(--ease);
  }
  .nav-tab:hover {
    color: var(--ink2);
  }
  .nav-tab.active {
    color: var(--ink);
    font-weight: 600;
  }
  .nav-tab.active::after {
    content: '';
    position: absolute;
    left: 0.85rem;
    right: 0.85rem;
    bottom: 0;
    height: 2px;
    background: var(--amber);
    border-radius: 2px 2px 0 0;
  }

  .utils {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    flex-shrink: 0;
  }

  .brc-orb-btn {
    position: relative;
    width: 34px;
    height: 34px;
    display: grid;
    place-items: center;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 50%;
    cursor: pointer;
    flex-shrink: 0;
    transition: background-color 140ms var(--ease), transform 140ms var(--ease), opacity 140ms var(--ease);
  }
  .brc-orb-btn:hover {
    background: var(--surf);
  }
  .brc-orb-btn:disabled {
    cursor: wait;
    opacity: 0.55;
  }
  .brc-orb {
    width: 11px;
    height: 11px;
    border-radius: 50%;
    background: transparent;
    border: 2px solid var(--mut2);
    transition: background-color 150ms var(--ease), border-color 150ms var(--ease), box-shadow 150ms var(--ease), transform 150ms var(--ease);
  }
  .brc-orb-btn:hover .brc-orb {
    border-color: var(--ok);
    box-shadow: 0 0 0 4px var(--ok-soft);
  }
  .brc-orb-btn.connected .brc-orb {
    background: var(--ok);
    border-color: var(--ok);
    box-shadow: 0 0 0 3px var(--ok-soft);
  }
  .brc-orb-btn.connected:hover .brc-orb {
    box-shadow: 0 0 0 4px var(--bad-soft);
    transform: scale(0.92);
  }
  .brc-orb-btn.mismatch .brc-orb {
    background: var(--bad);
    border-color: var(--bad);
    box-shadow: 0 0 0 3px var(--bad-soft);
  }
  .brc-orb-btn.busy .brc-orb {
    animation: orb-pulse 900ms ease-in-out infinite;
  }
  @keyframes orb-pulse {
    0%, 100% {
      transform: scale(1);
      opacity: 1;
    }
    50% {
      transform: scale(0.8);
      opacity: 0.45;
    }
  }
  .agents-btn {
    height: 32px;
    padding: 0 0.62rem;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink2);
    font-size: 13px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .agents-btn:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .agents-btn.on {
    border-color: var(--amber);
    color: var(--amber);
  }
  .ag-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .ag-dot.live {
    background: var(--ok);
  }
  .ag-dot.pending {
    background: var(--amber);
  }
  .ag-count {
    font-size: 12px;
    color: var(--ok);
    font-weight: 600;
    font-variant-numeric: tabular-nums;
  }
  .ag-count.pending {
    color: var(--amber);
  }
  .ico-btn {
    position: relative;
    width: 34px;
    height: 34px;
    display: grid;
    place-items: center;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 8px;
    color: var(--mut);
    cursor: pointer;
    flex-shrink: 0;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .ico-btn:hover {
    background: var(--surf);
    color: var(--ink);
  }
  .ico-btn.on {
    background: var(--surf);
    border-color: var(--line2);
    color: var(--amber);
  }
  .ico-dot {
    position: absolute;
    top: 6px;
    right: 6px;
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--amber);
  }
  .kbd-btn {
    height: 28px;
    padding: 0 0.48rem;
    margin-left: 0.25rem;
    background: transparent;
    border: 1px solid var(--line);
    border-radius: 6px;
    color: var(--mut2);
    font-size: 12px;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .kbd-btn:hover {
    color: var(--ink);
    border-color: var(--line2);
  }

  @media (max-width: 720px) {
    .hdr-inner {
      height: auto;
      grid-template-columns: auto auto;
      grid-template-rows: 48px 42px;
      gap: 0;
      padding: 0 1rem;
    }
    .primary-nav {
      grid-column: 1 / -1;
      grid-row: 2;
      justify-content: flex-start;
      gap: 0.15rem;
      border-top: 1px solid var(--line);
      overflow-x: auto;
      scrollbar-width: none;
    }
    .primary-nav::-webkit-scrollbar {
      display: none;
    }
    .nav-tab {
      height: 42px;
      padding: 0 0.52rem;
      font-size: 13.5px;
    }
    .utils {
      justify-self: end;
    }
    .kbd-btn {
      display: none;
    }
  }
</style>
