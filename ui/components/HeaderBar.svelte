<script lang="ts">
  import type { StageLens, UtilitySheet } from '../lib/types'

  interface Props {
    lens: StageLens
    sheet: UtilitySheet
    marketEnabled: boolean
    live: boolean
    queuedCount: number
    countdownSec: number
    marketAttention: boolean
    undockedCount: number
    activeWire: string
    onSelectLens: (next: StageLens) => void
    onToggleSheet: (next: UtilitySheet) => void
    onOpenPalette: () => void
  }

  let {
    lens,
    sheet,
    marketEnabled,
    live,
    queuedCount,
    countdownSec,
    marketAttention,
    undockedCount,
    activeWire,
    onSelectLens,
    onToggleSheet,
    onOpenPalette
  }: Props = $props()

  const ringCirc = 2 * Math.PI * 5.5
  const ringOffset = $derived(
    queuedCount > 0 ? ringCirc * (1 - Math.max(0, Math.min(20, 20 - countdownSec)) / 20) : 0
  )

  const stages = $derived.by<Array<{ id: StageLens; label: string }>>(() => {
    const base: Array<{ id: StageLens; label: string }> = [
      { id: 'remember', label: 'Remember' },
      { id: 'anchor', label: 'Anchor' },
      { id: 'prove', label: 'Prove' },
      { id: 'verify', label: 'Verify' }
    ]
    if (marketEnabled) base.push({ id: 'market', label: 'Market' })
    return base
  })
</script>

<header class="hdr">
  <div class="hdr-inner">
    <button type="button" class="brand" onclick={() => onSelectLens('remember')} aria-label="Nektar">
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
        <span class="offline-dot" title="Reconnecting…"></span>
      {/if}
    </button>

    <nav class="pipe-nav" aria-label="Memory pipeline">
      {#each stages as st, i (st.id)}
        {@const active = lens === st.id}
        <button
          type="button"
          class="stage-btn"
          class:active
          aria-current={active ? 'page' : undefined}
          onclick={() => onSelectLens(st.id)}
        >
          {#if st.id === 'anchor' && queuedCount > 0}
            <svg viewBox="0 0 14 14" width="14" height="14" class="mini-ring" aria-hidden="true">
              <circle cx="7" cy="7" r="5.5" class="mr-bg" />
              <circle cx="7" cy="7" r="5.5" class="mr-fg" stroke-dasharray={ringCirc} stroke-dashoffset={ringOffset} />
            </svg>
          {/if}
          <span>{st.label}</span>
          {#if st.id === 'market' && marketAttention}
            <span class="attn-dot" aria-hidden="true"></span>
          {/if}
        </button>

        {#if i < stages.length - 1}
          {@const wKey = `${i + 1}-${i + 2}`}
          {@const firing = activeWire === wKey}
          <span class="wire" class:firing aria-hidden="true">
            <svg viewBox="0 0 22 12" width="22" height="12">
              <line x1="2" y1="6" x2="18" y2="6" class="wl" />
              <polyline points="14,3 18.5,6 14,9" class="wa" />
              {#if firing}
                <circle cy="6" r="2.4" class="wp" />
              {/if}
            </svg>
          </span>
        {/if}
      {/each}
    </nav>

    <div class="utils">
      <button
        type="button"
        class="ico-btn"
        class:on={sheet === 'apps'}
        onclick={() => onToggleSheet(sheet === 'apps' ? 'none' : 'apps')}
        aria-label="AI apps"
        title="Connected AI apps"
      >
        <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
          <path d="M12 3v4M12 17v4M4.93 6.93l2.83 2.83M16.24 14.24l2.83 2.83M3 12h4M17 12h4" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
          <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.7" />
        </svg>
        {#if undockedCount > 0}
          <span class="ico-dot"></span>
        {/if}
      </button>

      <button
        type="button"
        class="ico-btn"
        class:on={sheet === 'wallet'}
        onclick={() => onToggleSheet(sheet === 'wallet' ? 'none' : 'wallet')}
        aria-label="Wallet and limits"
        title="Wallet & safety limits"
      >
        <svg viewBox="0 0 24 24" width="17" height="17" aria-hidden="true">
          <rect x="3" y="6" width="18" height="13" rx="2.5" fill="none" stroke="currentColor" stroke-width="1.7" />
          <path d="M15.5 12.5h5.5" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" />
          <circle cx="16" cy="12.5" r="1" fill="currentColor" />
        </svg>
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

      <button type="button" class="kbd-btn" onclick={onOpenPalette} aria-label="Quick jump" title="Quick jump (Ctrl+K)">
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
    background: rgb(20 17 16 / 92%);
    backdrop-filter: blur(12px);
    border-bottom: 1px solid var(--line);
  }
  .hdr-inner {
    max-width: 1180px;
    margin: 0 auto;
    height: 54px;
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
    letter-spacing: -0.035em;
  }
  .offline-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--bad);
  }

  .pipe-nav {
    display: flex;
    align-items: center;
    justify-content: center;
    gap: 0.15rem;
    overflow-x: auto;
    scrollbar-width: none;
    min-width: 0;
  }
  .pipe-nav::-webkit-scrollbar {
    display: none;
  }

  .stage-btn {
    position: relative;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    height: 54px;
    padding: 0 0.72rem;
    background: none;
    border: 0;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: color 150ms var(--ease);
  }
  .stage-btn:hover {
    color: var(--ink2);
  }
  .stage-btn.active {
    color: var(--ink);
    font-weight: 600;
  }
  .stage-btn.active::after {
    content: '';
    position: absolute;
    left: 0.6rem;
    right: 0.6rem;
    bottom: 0;
    height: 2px;
    background: var(--amber);
    border-radius: 2px 2px 0 0;
  }

  .mini-ring {
    transform: rotate(-90deg);
    flex-shrink: 0;
  }
  .mr-bg {
    fill: none;
    stroke: var(--line2);
    stroke-width: 1.6;
  }
  .mr-fg {
    fill: none;
    stroke: var(--amber);
    stroke-width: 1.8;
    stroke-linecap: round;
    transition: stroke-dashoffset 450ms linear;
  }

  .attn-dot {
    width: 6px;
    height: 6px;
    border-radius: 50%;
    background: var(--amber);
  }

  .wire {
    display: inline-flex;
    align-items: center;
    opacity: 0.45;
    flex-shrink: 0;
    transition: opacity 150ms var(--ease);
  }
  .wire.firing {
    opacity: 1;
  }
  .wl {
    stroke: var(--line2);
    stroke-width: 1.3;
  }
  .wa {
    fill: none;
    stroke: var(--mut2);
    stroke-width: 1.3;
    stroke-linecap: round;
    stroke-linejoin: round;
  }
  .wire.firing .wl,
  .wire.firing .wa {
    stroke: var(--amber);
  }
  .wp {
    fill: var(--amber-hi);
    animation: spark 620ms var(--ease) forwards;
  }
  @keyframes spark {
    0% {
      transform: translateX(2px);
      opacity: 0.2;
    }
    25% {
      opacity: 1;
    }
    85% {
      opacity: 1;
    }
    100% {
      transform: translateX(18px);
      opacity: 0;
    }
  }

  .utils {
    display: flex;
    align-items: center;
    gap: 0.2rem;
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
    top: 7px;
    right: 7px;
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
    font-size: var(--text-sm);
    cursor: pointer;
    transition: color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .kbd-btn:hover {
    color: var(--ink);
    border-color: var(--line2);
  }

  @media (max-width: 780px) {
    .hdr-inner {
      height: auto;
      grid-template-columns: auto auto;
      grid-template-rows: 48px 42px;
      gap: 0;
      padding: 0 1rem;
    }
    .pipe-nav {
      grid-column: 1 / -1;
      grid-row: 2;
      justify-content: flex-start;
      border-top: 1px solid var(--line);
    }
    .stage-btn {
      height: 42px;
      padding: 0 0.6rem;
    }
    .utils {
      justify-self: end;
    }
    .kbd-btn {
      display: none;
    }
  }
</style>
