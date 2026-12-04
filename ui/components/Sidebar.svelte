<script lang="ts">
  import type { NavTab } from '../lib/types'

  interface Props {
    tab: NavTab
    live: boolean
    network: string
    dockedCount: number
    detectedUndocked: number
    pendingApprovals: number
    connectedHubs: number
    onSelect: (t: NavTab) => void
    onOpenDock: () => void
    onOpenPalette: (mode?: 'ask' | 'cmd') => void
  }

  let {
    tab,
    live,
    network,
    dockedCount,
    detectedUndocked,
    pendingApprovals,
    connectedHubs,
    onSelect,
    onOpenDock,
    onOpenPalette
  }: Props = $props()
</script>

<aside class="rail">
  <div class="top">
    <button class="brand" onclick={() => onSelect('memories')} aria-label="Nektar home">
      <svg viewBox="0 0 400 400" width="24" height="24" class="logo" aria-hidden="true">
        <rect width="400" height="400" fill="#18181c" rx="88" />
        <path
          fill="#f7991b"
          d="M 195 55 C 178 55 164 63 157 80 C 153 100 149 112 143 124 C 136 139 115 158 93 186 C 80 206 73 226 72 250 C 71 277 79 306 98 329 C 117 352 150 372 190 377 C 232 380 255 356 259 322 C 261 296 274 273 296 251 C 310 234 318 210 318 186 C 318 158 312 137 302 120 C 292 102 276 84 260 74 C 245 64 218 55 195 55 Z"
        />
        <circle cx="307" cy="78" r="38" fill="#f7991b" />
        <ellipse cx="163" cy="190" rx="20" ry="21" fill="#09090b" />
        <ellipse cx="231" cy="190" rx="20" ry="21" fill="#09090b" />
        <path d="M 150 265.5 C 161 279 176 287 196 288 C 216 287 230 278 243 265" fill="none" stroke="#09090b" stroke-width="24" stroke-linecap="round" />
      </svg>
      <span class="bname">nektar</span>
      <span class="dot" class:off={!live} title={live ? `Connected (${network})` : 'Offline'}></span>
    </button>

    <nav class="nav" aria-label="Primary">
      <button class="ni" class:active={tab === 'memories'} onclick={() => onSelect('memories')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <path d="M4 6.5A2.5 2.5 0 0 1 6.5 4H20v15H6.5A2.5 2.5 0 0 0 4 21.5V6.5z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" />
          <path d="M8 9h8M8 13h5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
        </svg>
        <span class="lbl">Memories</span>
      </button>

      <button class="ni" class:active={tab === 'market'} onclick={() => onSelect('market')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <path d="M13 3L4 14h7l-1 7 9-11h-7l1-7z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" />
        </svg>
        <span class="lbl">Market</span>
        {#if pendingApprovals > 0}<span class="badge num">{pendingApprovals}</span>{/if}
      </button>

      <button class="ni" class:active={tab === 'wallet'} onclick={() => onSelect('wallet')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <rect x="3" y="6" width="18" height="13" rx="2.5" fill="none" stroke="currentColor" stroke-width="1.8" />
          <path d="M15.5 12.5h5.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
          <circle cx="16" cy="12.5" r="1" fill="currentColor" />
        </svg>
        <span class="lbl">Wallet</span>
      </button>
    </nav>
  </div>

  <div class="foot">
    <button class="dock-pill" class:accent={detectedUndocked > 0 && dockedCount === 0} onclick={onOpenDock}>
      <span class="dd" class:on={dockedCount > 0}></span>
      <span class="lbl">
        {#if dockedCount > 0}
          {dockedCount} {dockedCount === 1 ? 'AI connected' : 'AIs connected'}
        {:else if detectedUndocked > 0}
          Connect AI ({detectedUndocked})
        {:else}
          Connect AI
        {/if}
      </span>
    </button>

    <button class="cmd-btn" onclick={() => onOpenPalette('cmd')}>
      <span class="lbl">Commands</span>
      <kbd>⌘K</kbd>
    </button>

    <button class="ni subtle" class:active={tab === 'settings'} onclick={() => onSelect('settings')}>
      <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
        <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.8" />
        <path d="M12 3v3M12 18v3M3 12h3M18 12h3M5.6 5.6l2.1 2.1M16.3 16.3l2.1 2.1M18.4 5.6l-2.1 2.1M7.7 16.3l-2.1 2.1" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
      </svg>
      <span class="lbl">Settings</span>
      {#if connectedHubs > 0}<span class="cnt num">{connectedHubs}</span>{/if}
    </button>
  </div>
</aside>

<style>
  .rail {
    position: sticky;
    top: 0;
    height: 100vh;
    display: flex;
    flex-direction: column;
    justify-content: space-between;
    padding: 1.15rem 0.75rem 1.1rem 0.5rem;
    border-right: 1px solid var(--line);
    background: var(--bg);
  }
  .top {
    display: flex;
    flex-direction: column;
    gap: 1.5rem;
  }
  .brand {
    display: inline-flex;
    align-items: center;
    gap: 0.55rem;
    background: none;
    border: 0;
    padding: 0.25rem 0.55rem;
    cursor: pointer;
    color: var(--ink);
    border-radius: 8px;
    width: fit-content;
    transition: background-color 140ms var(--ease);
  }
  .brand:hover { background: var(--surf); }
  .logo { border-radius: 6px; flex-shrink: 0; }
  .bname {
    font-size: 1.18rem;
    font-weight: 700;
    letter-spacing: -0.035em;
    color: var(--ink);
  }
  .dot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--ok);
  }
  .dot.off { background: var(--bad); }
  .nav,
  .foot {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .ni {
    display: flex;
    align-items: center;
    gap: 0.7rem;
    padding: 0.56rem 0.72rem;
    border-radius: 9px;
    border: 1px solid transparent;
    background: none;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    cursor: pointer;
    text-align: left;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .ni:hover {
    background: var(--surf);
    color: var(--ink);
  }
  .ni.active {
    background: var(--surf);
    border-color: var(--line);
    color: var(--ink);
    font-weight: 600;
  }
  .ni.active .ico { color: var(--amber); }
  .ni.subtle {
    font-size: var(--text-sm);
    padding: 0.48rem 0.72rem;
  }
  .ico {
    width: 17px;
    height: 17px;
    flex-shrink: 0;
  }
  .badge {
    margin-left: auto;
    background: var(--amber);
    color: #09090b;
    font-size: 11px;
    font-weight: 700;
    padding: 1px 6px;
    border-radius: 999px;
  }
  .cnt {
    margin-left: auto;
    font-size: 12px;
    color: var(--mut2);
  }
  .dock-pill {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    padding: 0.5rem 0.72rem;
    border-radius: 9px;
    background: var(--surf);
    border: 1px solid var(--line);
    color: var(--ink2);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    text-align: left;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .dock-pill:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .dock-pill.accent {
    border-color: var(--amber-line);
    color: var(--amber);
  }
  .dd {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .dd.on { background: var(--ok); }
  .cmd-btn {
    display: flex;
    align-items: center;
    justify-content: space-between;
    padding: 0.46rem 0.72rem;
    border-radius: 9px;
    background: transparent;
    border: 1px solid var(--line);
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .cmd-btn:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .cmd-btn kbd {
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    font-size: 11px;
    color: var(--mut2);
  }

  @media (max-width: 960px) and (min-width: 721px) {
    .rail { align-items: center; padding: 1rem 0.35rem; }
    .lbl, .bname, .cmd-btn kbd, .cnt { display: none; }
    .brand { padding: 0.35rem; }
    .ni, .dock-pill, .cmd-btn { justify-content: center; padding: 0.6rem; }
  }

  @media (max-width: 720px) {
    .rail {
      position: fixed;
      inset: auto 0 0 0;
      height: 58px;
      z-index: 40;
      flex-direction: row;
      align-items: center;
      justify-content: space-around;
      padding: 0 0.5rem;
      border-right: 0;
      border-top: 1px solid var(--line);
      background: rgb(9 9 11 / 94%);
      backdrop-filter: blur(12px);
    }
    .top {
      flex-direction: row;
      flex: 1;
      gap: 0;
    }
    .brand, .cmd-btn, .dock-pill { display: none; }
    .nav {
      flex-direction: row;
      width: 100%;
      justify-content: space-around;
    }
    .foot {
      flex-direction: row;
    }
    .ni {
      flex-direction: column;
      gap: 2px;
      padding: 0.35rem 0.65rem;
      font-size: 11px;
    }
  }
</style>
