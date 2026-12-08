<script lang="ts">
  import { onMount } from 'svelte'
  import type { Brc100Provider, State } from '../lib/types'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import { fmtCompactSats, fmtSats, shortHash } from '../lib/format'

  interface WalletAction {
    txid?: string
    satoshis?: number
    status?: string
    description?: string
    isOutgoing?: boolean
    labels?: string[]
  }

  interface Props {
    s: State
    marketEnabled: boolean
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
    onOpenSettings?: () => void
  }

  let { s, marketEnabled, onRefresh, onToast, onConfirm, onOpenSettings }: Props = $props()

  let busy = $state(false)
  let actions = $state<WalletAction[]>([])
  let selectedProvider = $state<Exclude<Brc100Provider, null | 'Embedded BRC-100'>>('BSV Desktop')
  let showTech = $state(false)

  // Safety guardrail presets (synced from active Cedar policy)
  let profile = $state<'secure' | 'standard' | 'easy'>('standard')
  let maxPerDeal = $state('250')
  let maxPerDay = $state('20000')
  let lastCapSync = $state('')

  const brc100 = $derived(s.treasury.brc100)
  const connected = $derived(Boolean(brc100?.connected))
  const networkMatched = $derived(Boolean(brc100?.connected && brc100?.networkMatched))
  const readOnlySats = $derived(brc100?.readOnlySats ?? s.treasury.sats ?? 0)
  const confirmedSats = $derived(brc100?.confirmedSats ?? s.treasury.confirmedSats ?? 0)
  const endpoint = $derived(brc100?.endpoint ?? 'http://127.0.0.1:3321')
  const isEmbedded = $derived((brc100?.custodyMode ?? s.treasury.walletMode) === 'embedded')
  const killSwitchOn = $derived(Boolean(s.autonomy?.killSwitch))
  const activePolicies = $derived((s.settings?.policies ?? []).filter((p) => p.active && !p.revokedAt))

  const spentToday = $derived(s.treasury.spendGuard?.spentToday ?? s.treasury.dailySpent ?? 0)
  const dailyCap = $derived(Math.max(1, s.marketBook?.activePolicy?.maxPerDay ?? s.treasury.spendGuard?.maxPerDay ?? 20000))
  const spendPct = $derived(Math.min(100, Math.round((spentToday / dailyCap) * 100)))

  $effect(() => {
    const ap = s.marketBook?.activePolicy
    const sg = s.treasury.spendGuard
    const deal = ap?.maxPerDeal ?? s.treasury.perDealCapSats ?? 250
    const day = ap?.maxPerDay ?? sg?.maxPerDay ?? 20000
    const key = `${deal}:${day}`
    if (key !== lastCapSync) {
      lastCapSync = key
      maxPerDeal = String(deal)
      maxPerDay = String(day)
      profile = deal <= 300 ? 'secure' : deal <= 2500 ? 'standard' : 'easy'
    }
  })

  async function loadActions() {
    try {
      const r = await fetch('/v1/wallet/actions?limit=25')
      if (r.ok) {
        const j = (await r.json()) as { actions?: WalletAction[] }
        actions = j.actions ?? []
      }
    } catch {}
  }

  onMount(() => {
    void loadActions()
  })

  async function connectBrc100() {
    if (busy) return
    busy = true
    try {
      const r = await operatorJSON<{ ok?: boolean; brc100?: { provider?: string }; desktopAvailable?: boolean; error?: string }>(
        'POST',
        '/v1/wallet/brc100/connect',
        { provider: selectedProvider, endpoint },
        'Connect BRC-100 Wallet'
      )
      if (!r) return
      if (!r.ok || !r.data.ok) {
        onToast(r.data.error ?? 'Could not connect BRC-100 Wallet', true)
        return
      }
      const prov = r.data.brc100?.provider || selectedProvider
      onToast(
        r.data.desktopAvailable
          ? `Connected ${prov} (${endpoint.replace(/^https?:\/\//, '')})`
          : `Connected ${prov}`
      )
      await onRefresh()
      await loadActions()
    } finally {
      busy = false
    }
  }

  async function disconnectBrc100() {
    if (busy) return
    busy = true
    try {
      const r = await operatorJSON<{ ok?: boolean; error?: string }>(
        'POST',
        '/v1/wallet/brc100/disconnect',
        {},
        'Disconnect BRC-100 Wallet'
      )
      if (!r) return
      if (!r.ok) {
        onToast(r.data.error ?? 'Disconnect failed', true)
        return
      }
      onToast('BRC-100 disconnected · browsing read-only')
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function refreshBalance() {
    if (busy) return
    busy = true
    try {
      const r = await postJSON<{ ok?: boolean; balanceSats?: number; error?: string }>('/v1/wallet/sync', {})
      if (!r.ok) {
        onToast(r.data.error ?? 'Refresh failed', true)
        return
      }
      onToast('Balance synced from BRC-100')
      await onRefresh()
      await loadActions()
    } finally {
      busy = false
    }
  }

  async function copyIdentityKey() {
    const key = brc100?.identityPubKey
    if (!key) return
    await navigator.clipboard.writeText(key).catch(() => {})
    onToast('Identity public key copied')
  }

  function pickPreset(p: 'secure' | 'standard' | 'easy') {
    profile = p
    if (p === 'secure') {
      maxPerDeal = '250'
      maxPerDay = '2000'
    } else if (p === 'standard') {
      maxPerDeal = '2000'
      maxPerDay = '20000'
    } else {
      maxPerDeal = '5000'
      maxPerDay = '50000'
    }
  }

  async function saveLimits() {
    busy = true
    try {
      const body: Record<string, unknown> = {
        preset: profile === 'secure' ? 'buyer' : 'both',
        profile,
        maxPerDeal: Math.max(1, parseInt(maxPerDeal, 10) || 250),
        maxPerDay: Math.max(1, parseInt(maxPerDay, 10) || 20000),
        zeroConfMax: profile === 'secure' ? 0 : 1000
      }
      if (s.network === 'main') {
        const ok = await onConfirm('Update spending limits', `Allow up to ${body.maxPerDeal} sats/deal and ${body.maxPerDay} sats/day?`)
        if (!ok) return
        body.confirm = 'I_UNDERSTAND'
      }
      const r = await operatorFetch('POST', '/v1/policies', body, 'Save safety limits')
      if (r && r.ok) {
        onToast('SpendGuard limits updated')
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function toggleKill() {
    const next = !killSwitchOn
    const r = await operatorFetch('POST', '/v1/automation/kill', { enabled: next }, next ? 'Pause trading' : 'Resume trading')
    if (r && r.ok) {
      onToast(next ? 'Trading paused' : 'Trading resumed')
      await onRefresh()
    }
  }

  const visibleActions = $derived(
    actions.filter((a) => {
      const d = (a.description ?? '').toLowerCase()
      return !d.includes('fuel fan-out') && !d.includes('fuel pool')
    })
  )
</script>

<div class="sheet-body">
  <!-- BRC-100 Wallet Session Card -->
  <div class="brc-card" data-testid="brc100-session-card">
    <div class="sec-hd">
      <div class="brc-title">
        <strong>BRC-100 Wallet</strong>
        <span class="xs mono mut">
          {connected ? (brc100?.provider ?? 'BSV Desktop') : 'Non-custodial'} · {endpoint.replace(/^https?:\/\//, '')}
        </span>
      </div>
      <span class="xs mono status-lbl" class:ok={connected && networkMatched} class:bad={connected && !networkMatched} class:amber={!connected}>
        {connected ? (networkMatched ? 'Connected' : 'Network mismatch') : 'Disconnected'}
      </span>
    </div>

    {#if connected}
      <div class="id-row mono xs">
        <span class="mut">Identity</span>
        <span class="id-val">
          <code>{brc100?.identityPubKey ? shortHash(brc100.identityPubKey, 12, 8) : '—'}</code>
          <button type="button" class="link-btn xs" onclick={() => void copyIdentityKey()}>Copy</button>
        </span>
      </div>
      <div class="id-row mono xs">
        <span class="mut">Network check</span>
        <span class:ok={networkMatched} class:bad={!networkMatched}>
          {networkMatched
            ? `${brc100?.walletNetwork === 'main' ? 'Mainnet' : 'Testnet'} verified (GetNetwork match)`
            : `Wallet=${brc100?.walletNetwork ?? '?'} vs Node=${s.network}`}
        </span>
      </div>
    {:else}
      <p class="mut sm">
        Browse Memories, Playground, Market, and Verify freely. Connect your BRC-100 Wallet to sign trades or seal memories.
      </p>
      <div class="provider-seg" role="group" aria-label="BRC-100 desktop provider">
        <button
          type="button"
          class:on={selectedProvider === 'BSV Desktop'}
          onclick={() => (selectedProvider = 'BSV Desktop')}
        >BSV Desktop</button>
        <button
          type="button"
          class:on={selectedProvider === 'Metanet Desktop'}
          onclick={() => (selectedProvider = 'Metanet Desktop')}
        >Metanet Desktop</button>
      </div>
    {/if}

    <div class="acts">
      {#if connected}
        <button type="button" class={networkMatched ? 'btn-ghost' : 'btn-pri'} disabled={busy} onclick={() => void refreshBalance()}>
          {busy ? 'Syncing…' : networkMatched ? 'Refresh balance' : 'Re-check wallet'}
        </button>
        <button type="button" class="btn-ghost" disabled={busy} onclick={() => void disconnectBrc100()}>
          Disconnect
        </button>
      {:else}
        <button type="button" class="btn-pri" disabled={busy} onclick={() => void connectBrc100()}>
          {busy ? 'Connecting…' : `Connect ${selectedProvider}`}
        </button>
      {/if}
    </div>
  </div>

  <!-- Balance & SpendGuard -->
  <div class="bal-block">
    <div class="sec-hd">
      <span class="mut xs mono">
        {isEmbedded ? 'LOCAL BRC-100 SQLITE CUSTODY' : 'READ-ONLY · CUSTODY IN BRC-100'}
      </span>
      {#if s.receipts.earned > 0}
        <span class="ok xs mono num">+{fmtSats(s.receipts.earned)}s earned</span>
      {/if}
    </div>
    <div class="bal num mono">
      {#if connected}
        {fmtSats(readOnlySats)} <small>sats</small>
      {:else}
        <span class="mut2">—</span> <small>connect wallet to view</small>
      {/if}
    </div>
    <p class="custody-note xs mut">
      {isEmbedded
        ? 'Raw private keys never leave internal/wallet. Run with --wallet client to delegate 100% of signing to BSV Desktop / Metanet Desktop.'
        : 'Zero local private keys in this dashboard. Deposits, addresses, and fund transfers stay exclusively inside BSV Desktop / Metanet Desktop.'}
    </p>

    <div class="sg-meter">
      <div class="sec-hd xs mono num">
        <span class="mut">Daily SpendGuard</span>
        <span>{fmtSats(spentToday)} / {fmtSats(dailyCap)} sats</span>
      </div>
      <div class="sg-track" aria-hidden="true">
        <div class="sg-fill" style={`width: ${spendPct}%`}></div>
      </div>
    </div>
  </div>

  {#if marketEnabled}
    <div class="sec">
      <div class="sec-hd">
        <strong>Spending safety</strong>
        <button type="button" class="kill-link" class:paused={killSwitchOn} onclick={() => void toggleKill()}>
          {killSwitchOn ? 'Resume trading' : 'Pause all trading'}
        </button>
      </div>
      <div class="presets">
        <button type="button" class:on={profile === 'secure'} onclick={() => pickPreset('secure')}>Cautious</button>
        <button type="button" class:on={profile === 'standard'} onclick={() => pickPreset('standard')}>Balanced</button>
        <button type="button" class:on={profile === 'easy'} onclick={() => pickPreset('easy')}>Open</button>
      </div>
      <div class="cap-row">
        <label>
          <span class="mut sm">Max / deal</span>
          <input type="number" class="in num mono" bind:value={maxPerDeal} />
        </label>
        <label>
          <span class="mut sm">Max / day</span>
          <input type="number" class="in num mono" bind:value={maxPerDay} />
        </label>
      </div>
      <div class="sec-hd">
        {#if onOpenSettings}
          <button type="button" class="link-btn sm" onclick={onOpenSettings}>
            {activePolicies.length > 0 ? 'Full Cedar policy →' : 'Configure Cedar policy →'}
          </button>
        {:else}
          <span class="mut sm">{activePolicies.length > 0 ? 'Cedar guardrails active' : 'Manual approval mode'}</span>
        {/if}
        <button type="button" class="btn-pri" disabled={busy} onclick={() => void saveLimits()}>Save limits</button>
      </div>
    </div>
  {/if}

  <div class="sec">
    <strong>Recent signed activity</strong>
    {#if visibleActions.length === 0}
      <p class="mut sm">No signed transactions yet.</p>
    {:else}
      <div class="act-list">
        {#each visibleActions.slice(0, 10) as a, i (a.txid || i)}
          <div class="act-row">
            <span class="act-desc">{(a.description || (a.isOutgoing ? 'Signed spend' : 'Received')).replace(/\bAnchor shard\b/i, 'Time-stamp seal')}</span>
            <span class="num mono sm" class:ok={!a.isOutgoing}>
              {a.isOutgoing ? '-' : '+'}{fmtCompactSats(Math.abs(a.satoshis ?? 0))}s
            </span>
          </div>
        {/each}
      </div>
    {/if}
  </div>

  <button type="button" class="fold-btn" onclick={() => (showTech = !showTech)}>
    {showTech ? 'Hide technical details ▾' : 'Technical details ▸'}
  </button>

  {#if showTech}
    <dl class="tech-kv mono num">
      <dt>Custody</dt><dd>{brc100?.custodyMode ?? s.treasury.walletMode ?? 'embedded'}</dd>
      <dt>Endpoint</dt><dd>{endpoint}</dd>
      <dt>Confirmed</dt><dd>{connected ? `${fmtSats(confirmedSats)} sats` : 'disconnected'}</dd>
      {#if s.treasury.spendGuard}
        <dt>Spent today</dt><dd>{fmtSats(s.treasury.spendGuard.spentToday)} / {fmtSats(s.treasury.spendGuard.maxPerDay)} sats</dd>
      {/if}
    </dl>
  {/if}
</div>

<style>
  .sheet-body {
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }
  .brc-card {
    padding: 0.85rem;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .brc-card p {
    margin: 0;
    line-height: 1.45;
  }
  .brc-title {
    display: flex;
    flex-direction: column;
    gap: 0.12rem;
  }
  .status-lbl {
    font-weight: 600;
  }
  .id-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding-top: 0.35rem;
    border-top: 1px solid var(--line);
  }
  .id-val {
    display: inline-flex;
    align-items: center;
    gap: 0.45rem;
    color: var(--ink2);
  }
  .provider-seg {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.35rem;
  }
  .provider-seg button {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 0.4rem 0.55rem;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .provider-seg button.on {
    border-color: var(--amber-line);
    color: var(--ink);
    background: var(--amber-soft);
    font-weight: 600;
  }

  .bal-block {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
  }
  .bal {
    font-size: 28px;
    font-weight: 700;
    letter-spacing: -0.03em;
    line-height: 1.15;
  }
  .bal small {
    font-size: 13px;
    font-weight: 500;
    color: var(--mut);
  }
  .custody-note {
    margin: 0;
    line-height: 1.45;
  }
  .sg-meter {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    margin-top: 0.25rem;
  }
  .sg-track {
    height: 4px;
    border-radius: 99px;
    background: var(--line);
    overflow: hidden;
  }
  .sg-fill {
    height: 100%;
    background: var(--amber);
    border-radius: 99px;
    transition: width 220ms var(--ease);
  }
  .acts {
    display: flex;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .sec-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .sec {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
    padding-top: 0.9rem;
    border-top: 1px solid var(--line);
  }
  .presets {
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 0.35rem;
  }
  .presets button {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 0.42rem;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .presets button.on {
    border-color: var(--amber-line);
    color: var(--ink);
    background: var(--amber-soft);
    font-weight: 600;
  }
  .cap-row {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.55rem;
  }
  .cap-row label {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .in {
    width: 100%;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.65rem;
    font-size: var(--text-sm);
  }
  .act-list {
    display: flex;
    flex-direction: column;
  }
  .act-row {
    display: flex;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.5rem 0;
    border-bottom: 1px solid var(--line);
    font-size: var(--text-sm);
  }
  .act-desc {
    color: var(--ink2);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .kill-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--bad);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .kill-link.paused {
    color: var(--ok);
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 0.42rem 0.88rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.38rem 0.78rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .link-btn,
  .fold-btn {
    background: none;
    border: 0;
    padding: 0;
    font-size: var(--text-sm);
    cursor: pointer;
    text-align: left;
  }
  .link-btn {
    color: var(--amber);
  }
  .fold-btn {
    color: var(--mut);
  }
  .tech-kv {
    margin: 0;
    padding: 0.65rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    display: grid;
    grid-template-columns: 88px minmax(0, 1fr);
    gap: 0.28rem 0.6rem;
    font-size: 12px;
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
    word-break: break-all;
  }
  .xs {
    font-size: 11.5px;
  }
  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
  }
  .mut2 {
    color: var(--mut2);
  }
  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  .bad {
    color: var(--bad);
  }
</style>
