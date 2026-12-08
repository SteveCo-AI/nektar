<script lang="ts">
  import type { Brc100WalletState, StageLens, UtilitySheet } from '../lib/types'
  import { fmtCompactSats } from '../lib/format'
  import type { ResolvedTheme } from '../lib/theme'

  interface Props {
    lens: StageLens
    sheet: UtilitySheet
    marketEnabled: boolean
    live: boolean
    undockedCount: number
    brc100?: Brc100WalletState
    theme: ResolvedTheme
    onToggleTheme: () => void
    onSelectLens: (next: StageLens) => void
    onToggleSheet: (next: UtilitySheet) => void
    onOpenPalette: () => void
  }

  let {
    lens,
    sheet,
    marketEnabled,
    live,
    undockedCount,
    brc100,
    theme,
    onToggleTheme,
    onSelectLens,
    onToggleSheet,
    onOpenPalette
  }: Props = $props()

  const walletConnected = $derived(Boolean(brc100?.connected))
  const networkMatched = $derived(Boolean(brc100?.connected && brc100?.networkMatched))
  const readOnlySats = $derived(brc100?.readOnlySats ?? 0)

  const tabs = $derived.by<Array<{ id: StageLens; label: string }>>(() => {
    const base: Array<{ id: StageLens; label: string }> = [
      { id: 'playground', label: 'Playground' },
      { id: 'memories', label: 'Memories' }
    ]
    if (marketEnabled) base.push({ id: 'market', label: 'Market' })
    base.push({ id: 'verify', label: 'Verify' })
    base.push({ id: 'metrics', label: 'Metrics' })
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
        class="brc-btn mono num"
        class:on={sheet === 'wallet'}
        class:connected={walletConnected && networkMatched}
        class:mismatch={walletConnected && !networkMatched}
        onclick={() => onToggleSheet(sheet === 'wallet' ? 'none' : 'wallet')}
        aria-label={walletConnected ? 'BRC-100 Wallet connected' : 'Connect BRC-100 Wallet'}
        title={walletConnected
          ? `BRC-100 (${brc100?.provider ?? 'BSV Desktop'}) · Balance`
          : 'Connect BRC-100 Wallet to sign'}
      >
        <span class="brc-dot" aria-hidden="true"></span>
        {#if walletConnected && networkMatched}
          <span>BRC-100</span>
          <span class="brc-sep">·</span>
          <span class="brc-sats">{fmtCompactSats(readOnlySats)}s</span>
        {:else if walletConnected}
          <span>BRC-100 · Mismatch</span>
        {:else}
          <span>Connect BRC-100</span>
        {/if}
      </button>

      <button
        type="button"
        class="ico-btn"
        class:on={sheet === 'apps'}
        onclick={() => onToggleSheet(sheet === 'apps' ? 'none' : 'apps')}
        aria-label="AI apps"
        title={undockedCount > 0 ? `Connected AI apps (${undockedCount} available)` : 'Connected AI apps'}
      >
        <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
          <path d="M12 3v4M12 17v4M4.93 6.93l2.83 2.83M16.24 14.24l2.83 2.83M3 12h4M17 12h4" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
          <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.7" />
        </svg>
        {#if undockedCount > 0}
          <span class="ico-dot" aria-hidden="true"></span>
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
          <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.7" />
          <path d="M12 3v3M12 18v3M3 12h3M18 12h3M5.6 5.6l2.1 2.1M16.3 16.3l2.1 2.1M18.4 5.6l-2.1 2.1M7.7 16.3l-2.1 2.1" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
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

  .brc-btn {
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    height: 30px;
    padding: 0 0.65rem;
    background: transparent;
    border: 1px solid var(--amber-line);
    border-radius: 7px;
    color: var(--amber);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
    flex-shrink: 0;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .brc-btn:hover,
  .brc-btn.on {
    background: var(--amber-soft);
  }
  .brc-btn.connected {
    border-color: var(--line2);
    color: var(--ink2);
  }
  .brc-btn.connected:hover,
  .brc-btn.connected.on {
    background: var(--surf);
    color: var(--ink);
    border-color: var(--ok-line);
  }
  .brc-btn.mismatch {
    border-color: var(--bad-line);
    color: var(--bad);
  }
  .brc-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .brc-btn.connected .brc-dot {
    background: var(--ok);
  }
  .brc-btn.mismatch .brc-dot {
    background: var(--bad);
  }
  .brc-sep {
    color: var(--mut2);
  }
  .brc-sats {
    color: var(--ink);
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
