<script lang="ts">
  import type { NavTab, RoleMode } from '../lib/types'
  import { fmtCompactSats } from '../lib/format'
  import { switchNetworkProfile } from '../lib/api'

  interface Props {
    tab: NavTab
    roleMode: RoleMode
    live: boolean
    network: string
    sats: number
    isDesktopCustody: boolean
    memoryCount: number
    dockedCount: number
    detectedUndocked: number
    pendingApprovals: number
    connectedHubs: number
    onSelect: (t: NavTab) => void
    onRoleModeChange: (m: RoleMode) => void
    onOpenPalette: () => void
  }

  let {
    tab,
    roleMode,
    live,
    network,
    sats,
    isDesktopCustody,
    memoryCount,
    dockedCount,
    detectedUndocked,
    pendingApprovals,
    connectedHubs,
    onSelect,
    onRoleModeChange,
    onOpenPalette
  }: Props = $props()

  const isMain = $derived(network === 'main' || network === 'mainnet')
  const netPort = $derived(isMain ? 18420 : network === 'testnet' ? 18430 : 18440)
  const netLabel = $derived(isMain ? 'MAINNET' : network === 'testnet' ? 'TESTNET' : network.toUpperCase())
  let switchOpen = $state(false)
  let confirmMain = $state(false)
  let switchBusy = $state(false)
  let switchMsg = $state('')

  async function doSwitchNetwork(target: 'main' | 'test') {
    if (target === 'main' && !confirmMain) {
      switchMsg = 'Check I_UNDERSTAND first'
      return
    }
    switchBusy = true
    switchMsg = ''
    const res = await switchNetworkProfile(target, target === 'main' ? 'I_UNDERSTAND' : undefined)
    switchBusy = false
    if (!res || !res.ok) {
      switchMsg = res?.data?.error ?? 'Switch cancelled'
      return
    }
    if (res.data.daemonLive && res.data.url) {
      window.location.href = res.data.url
      return
    }
    const startErr = (res.data as { startError?: string }).startError
    switchMsg = startErr
      ? `Switched profile to ${res.data.network.toUpperCase()} (:${res.data.port}), but daemon failed to start: ${startErr}`
      : `Switched profile to ${res.data.network.toUpperCase()} (:${res.data.port}). Start with: nektar up --network ${res.data.network}${res.data.network === 'main' ? ' --confirm I_UNDERSTAND' : ''}`
  }
</script>

<aside class="rail">
  <div class="top">
    <div class="brand-wrap">
      <button type="button" class="brand" onclick={() => onSelect('overview')} aria-label="Nektar overview">
        <svg viewBox="0 0 400 400" width="26" height="26" class="logo" aria-hidden="true">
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
        <span class="bname">nektar</span>
      </button>
      <button
        type="button"
        class="live-chip"
        class:emerald={isMain}
        class:amber={!isMain}
        class:off={!live}
        onclick={() => (switchOpen = !switchOpen)}
        title={live ? `${netLabel} :${netPort} — click to switch network` : 'Reconnecting'}
      >
        <span class="dot"></span>
        <span class="net-txt">{netLabel} :{netPort}</span>
      </button>
    </div>

    {#if switchOpen}
      <div class="net-popover">
        <div class="np-title">Hermetic Profile Switchboard</div>
        <div class="np-sub">Isolated DB, keys, TOFU pins &amp; dual-ports (:18420 / :18430)</div>
        {#if isMain}
          <button type="button" class="np-btn amber" disabled={switchBusy} onclick={() => doSwitchNetwork('test')}>
            Switch to Testnet (:18430)
          </button>
        {:else}
          <label class="np-chk">
            <input type="checkbox" bind:checked={confirmMain} />
            <span>I_UNDERSTAND (real BSV)</span>
          </label>
          <button type="button" class="np-btn emerald" disabled={switchBusy} onclick={() => doSwitchNetwork('main')}>
            Switch to Mainnet (:18420)
          </button>
        {/if}
        {#if switchMsg}<div class="np-msg">{switchMsg}</div>{/if}
      </div>
    {/if}

    <!-- Role Focus Switch (First-Principles: AI User vs Operator) -->
    <div class="role-seg" role="tablist" aria-label="Workspace focus">
      <button
        type="button"
        role="tab"
        aria-selected={roleMode === 'ai'}
        class:on={roleMode === 'ai'}
        onclick={() => onRoleModeChange('ai')}
      >
        AI user
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={roleMode === 'operator'}
        class:on={roleMode === 'operator'}
        onclick={() => onRoleModeChange('operator')}
      >
        Operator
      </button>
    </div>

    <!-- Search / Jump (yours-wallet style) -->
    <button type="button" class="search-btn" onclick={onOpenPalette}>
      <svg viewBox="0 0 24 24" class="ico-sm" aria-hidden="true">
        <circle cx="11" cy="11" r="7" fill="none" stroke="currentColor" stroke-width="1.8" />
        <path d="M20 20l-3.5-3.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
      </svg>
      <span class="lbl">Jump…</span>
      <kbd>⌘K</kbd>
    </button>

    <nav class="nav" aria-label="Primary">
      <div class="group-lbl">Workspace</div>

      <button type="button" class="ni" class:active={tab === 'overview'} onclick={() => onSelect('overview')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <circle cx="12" cy="12" r="8" fill="none" stroke="currentColor" stroke-width="1.8" />
          <circle cx="12" cy="12" r="2.5" fill="currentColor" />
        </svg>
        <span class="lbl">Overview</span>
      </button>

      <button type="button" class="ni" class:active={tab === 'memories'} onclick={() => onSelect('memories')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <path d="M4 6.5A2.5 2.5 0 0 1 6.5 4H20v15H6.5A2.5 2.5 0 0 0 4 21.5V6.5z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" />
          <path d="M8 9h8M8 13h5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
        </svg>
        <span class="lbl">Memories</span>
        {#if memoryCount > 0}<span class="cnt num">{memoryCount}</span>{/if}
      </button>

      <button type="button" class="ni" class:active={tab === 'apps'} onclick={() => onSelect('apps')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <path d="M12 3v4M12 17v4M4.93 6.93l2.83 2.83M16.24 14.24l2.83 2.83M3 12h4M17 12h4" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
          <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.8" />
        </svg>
        <span class="lbl">AI apps</span>
        {#if dockedCount > 0}
          <span class="cnt ok num">{dockedCount}</span>
        {:else if detectedUndocked > 0}
          <span class="badge num">{detectedUndocked}</span>
        {/if}
      </button>

      {#if roleMode === 'operator'}
        <div class="group-lbl">Economy</div>

        <button type="button" class="ni" class:active={tab === 'market'} onclick={() => onSelect('market')}>
          <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
            <path d="M13 3L4 14h7l-1 7 9-11h-7l1-7z" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linejoin="round" />
          </svg>
          <span class="lbl">Market</span>
          {#if pendingApprovals > 0}<span class="badge num">{pendingApprovals}</span>{/if}
        </button>

        <button type="button" class="ni" class:active={tab === 'wallet'} onclick={() => onSelect('wallet')}>
          <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
            <rect x="3" y="6" width="18" height="13" rx="2.5" fill="none" stroke="currentColor" stroke-width="1.8" />
            <path d="M15.5 12.5h5.5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
            <circle cx="16" cy="12.5" r="1" fill="currentColor" />
          </svg>
          <span class="lbl">Wallet</span>
          {#if !isDesktopCustody && sats > 0}<span class="cnt num">{fmtCompactSats(sats)}</span>{/if}
        </button>
      {/if}

      <div class="group-lbl">Tools</div>

      <button type="button" class="ni" class:active={tab === 'commands'} onclick={() => onSelect('commands')}>
        <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
          <rect x="3" y="4" width="18" height="16" rx="2.5" fill="none" stroke="currentColor" stroke-width="1.8" />
          <path d="M7 10l3 2.5L7 15M12 15h5" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" />
        </svg>
        <span class="lbl lbl-desk">Commands</span>
        <span class="lbl lbl-mob">CLI</span>
      </button>

      {#if roleMode === 'operator'}
        <button type="button" class="ni" class:active={tab === 'system'} onclick={() => onSelect('system')}>
          <svg viewBox="0 0 24 24" class="ico" aria-hidden="true">
            <circle cx="12" cy="12" r="3" fill="none" stroke="currentColor" stroke-width="1.8" />
            <path d="M12 3v3M12 18v3M3 12h3M18 12h3M5.6 5.6l2.1 2.1M16.3 16.3l2.1 2.1M18.4 5.6l-2.1 2.1M7.7 16.3l-2.1 2.1" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" />
          </svg>
          <span class="lbl">System</span>
          {#if connectedHubs > 0}<span class="cnt num">{connectedHubs}</span>{/if}
        </button>
      {/if}
    </nav>
  </div>

  <div class="foot">
    {#if roleMode === 'ai'}
      <button type="button" class="mode-hint" onclick={() => onRoleModeChange('operator')}>
        <span>Need Market, Wallet, or Hubs?</span>
        <strong>Switch to Operator →</strong>
      </button>
    {:else}
      <div class="foot-status">
        <span class="dot" class:off={!live}></span>
        <span>{live ? 'SSE stream active' : 'Reconnecting…'}</span>
      </div>
    {/if}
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
    padding: 1rem 0.8rem 1rem 0.85rem;
    border-right: 1px solid var(--line);
    background: var(--bg-deep);
    overflow-y: auto;
  }
  .top {
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
  }
  .brand-wrap {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.45rem;
    padding: 0.1rem 0.25rem;
  }
  .brand {
    display: inline-flex;
    align-items: center;
    gap: 0.55rem;
    background: none;
    border: 0;
    padding: 0.15rem 0.25rem;
    cursor: pointer;
    color: var(--ink);
    border-radius: 8px;
    transition: background-color 140ms var(--ease);
  }
  .brand:hover {
    background: var(--surf);
  }
  .logo {
    border-radius: 7px;
    flex-shrink: 0;
    border: 1px solid var(--line);
  }
  .bname {
    font-size: 1.15rem;
    font-weight: 700;
    letter-spacing: -0.035em;
    color: var(--ink);
  }
  .live-chip {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    font-size: 11px;
    font-weight: 700;
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    padding: 0.22rem 0.52rem;
    border-radius: 999px;
    cursor: pointer;
    border: 1px solid var(--line);
    background: var(--surf);
    color: var(--mut);
  }
  .live-chip.amber {
    border-color: #f7991b;
    background: rgba(247, 153, 27, 0.14);
    color: #f7991b;
  }
  .live-chip.amber .dot {
    background: #f7991b;
  }
  .live-chip.emerald {
    border-color: #10b981;
    background: rgba(16, 185, 129, 0.14);
    color: #10b981;
  }
  .live-chip.emerald .dot {
    background: #10b981;
  }
  .net-popover {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 9px;
    padding: 0.6rem 0.65rem;
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .np-title {
    font-size: 12px;
    font-weight: 700;
    color: var(--ink);
  }
  .np-sub {
    font-size: 11px;
    color: var(--mut);
  }
  .np-chk {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    font-size: 11px;
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    color: var(--ink);
  }
  .np-btn {
    border-radius: 6px;
    padding: 0.35rem 0.55rem;
    font-size: 11.5px;
    font-weight: 700;
    cursor: pointer;
    border: 1px solid transparent;
  }
  .np-btn.amber {
    background: #f7991b;
    color: #120e0c;
  }
  .np-btn.emerald {
    background: #10b981;
    color: #052218;
  }
  .np-msg {
    font-size: 11px;
    color: #f7991b;
  }
  .dot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--ok);
    flex-shrink: 0;
  }
  .live-chip.off .dot,
  .dot.off {
    background: var(--bad);
  }
  .role-seg {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 2px;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 2px;
  }
  .role-seg button {
    background: transparent;
    border: 0;
    color: var(--mut);
    font-size: 12.5px;
    font-weight: 500;
    padding: 0.34rem 0.4rem;
    border-radius: 6px;
    cursor: pointer;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .role-seg button.on {
    background: var(--surf);
    color: var(--ink);
    font-weight: 600;
  }
  .search-btn {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    padding: 0.44rem 0.65rem;
    border-radius: 8px;
    background: var(--bg);
    border: 1px solid var(--line);
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .search-btn:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .search-btn kbd {
    margin-left: auto;
    font-family: 'JetBrains Mono', ui-monospace, monospace;
    font-size: 11px;
    color: var(--mut2);
    border: 1px solid var(--line);
    border-radius: 4px;
    padding: 0 4px;
  }
  .ico-sm {
    width: 14px;
    height: 14px;
    flex-shrink: 0;
  }
  .nav {
    display: flex;
    flex-direction: column;
    gap: 0.15rem;
  }
  .group-lbl {
    margin: 0.7rem 0 0.25rem;
    padding: 0 0.65rem;
    font-size: 12px;
    font-weight: 600;
    color: var(--mut2);
  }
  .group-lbl:first-child {
    margin-top: 0.15rem;
  }
  .ni {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    padding: 0.5rem 0.65rem;
    border-radius: 8px;
    border: 1px solid transparent;
    background: transparent;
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
  .ni.active .ico {
    color: var(--amber);
  }
  .ico {
    width: 16px;
    height: 16px;
    flex-shrink: 0;
  }
  .badge {
    margin-left: auto;
    background: var(--amber);
    color: #161312;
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
  .cnt.ok {
    color: var(--ok);
  }
  .foot {
    padding-top: 0.85rem;
    border-top: 1px solid var(--line);
  }
  .mode-hint {
    width: 100%;
    text-align: left;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 9px;
    padding: 0.58rem 0.72rem;
    display: flex;
    flex-direction: column;
    gap: 2px;
    cursor: pointer;
    font-size: 12px;
    color: var(--mut);
    transition: border-color 140ms var(--ease);
  }
  .mode-hint strong {
    color: var(--amber);
    font-weight: 600;
  }
  .mode-hint:hover {
    border-color: var(--amber-line);
  }
  .foot-status {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    padding: 0.25rem 0.5rem;
    font-size: 12px;
    color: var(--mut2);
  }

  .lbl-mob {
    display: none;
  }

  @media (max-width: 960px) and (min-width: 721px) {
    .rail {
      align-items: center;
      padding: 0.9rem 0.35rem;
    }
    .lbl,
    .bname,
    .net-txt,
    .role-seg,
    .group-lbl,
    .search-btn kbd,
    .cnt,
    .foot {
      display: none;
    }
    .brand-wrap {
      justify-content: center;
    }
    .live-chip {
      display: none;
    }
    .ni,
    .search-btn {
      justify-content: center;
      padding: 0.58rem;
    }
  }

  @media (max-width: 720px) {
    .rail {
      position: fixed;
      inset: auto 0 0 0;
      height: 58px;
      z-index: 40;
      flex-direction: row;
      align-items: center;
      padding: 0 0.2rem;
      border-right: 0;
      border-top: 1px solid var(--line);
      background: rgb(22 19 18 / 96%);
      backdrop-filter: blur(12px);
      overflow-x: auto;
      overflow-y: hidden;
      scrollbar-width: none;
    }
    .rail::-webkit-scrollbar {
      display: none;
    }
    .top {
      flex-direction: row;
      flex: 1;
      gap: 0;
      min-width: 0;
    }
    .brand-wrap,
    .role-seg,
    .search-btn,
    .group-lbl,
    .foot,
    .cnt {
      display: none;
    }
    .nav {
      flex-direction: row;
      width: 100%;
      justify-content: space-between;
      gap: 0;
    }
    .ni {
      flex: 1 1 0;
      min-width: 0;
      flex-direction: column;
      align-items: center;
      justify-content: center;
      gap: 2px;
      padding: 0.3rem 0.15rem;
      font-size: 10px;
      white-space: nowrap;
      border: 0;
    }
    .ni .lbl {
      overflow: hidden;
      text-overflow: ellipsis;
      max-width: 100%;
    }
    .ni .lbl-desk {
      display: none;
    }
    .ni .lbl-mob {
      display: inline;
    }
    .ni .badge {
      display: none;
    }
  }
</style>
