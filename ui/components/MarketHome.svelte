<script lang="ts">
  import type { DealFeedEntry, DockClient, MarketTapeEvent, NavTab, PeerInfo, PulseSignal, Receipt, State } from '../lib/types'
  import { operatorFetch } from '../lib/api'
  import MarketPulse from './MarketPulse.svelte'
  import CommodityTicker from './CommodityTicker.svelte'
  import QuickstartStrip from './QuickstartStrip.svelte'
  import MarketHomeTopBar from './MarketHomeTopBar.svelte'
  import MarketComposer from './MarketComposer.svelte'
  import MarketFeed from './MarketFeed.svelte'

  interface Props {
    s: State
    live: boolean
    pulse: PulseSignal | null
    dockedApps?: DockClient[]
    searchQuery: string
    faucetBusy: boolean
    prefillBuy?: { domain: string; sats: number; seq: number } | null
    sellInputEl?: HTMLTextAreaElement | null
    buyInputEl?: HTMLTextAreaElement | null
    onSearch: (q: string) => void
    onOpenPalette: () => void
    onOpenDock: () => void
    onApproveStarter: () => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onLocalPulse: (event: string, tape?: MarketTapeEvent) => void
    onNavigate: (tab: NavTab) => void
    onRequestFaucet: () => void
    onDecideApproval: (id: string, approve: boolean) => void
    onInspectDeal: (d: DealFeedEntry) => void
    onInspectPeer: (p: PeerInfo) => void
    onInspectReceipt: (r: Receipt) => void
  }

  let {
    s,
    live,
    pulse,
    dockedApps = [],
    searchQuery,
    faucetBusy,
    prefillBuy = null,
    sellInputEl = $bindable(null),
    buyInputEl = $bindable(null),
    onSearch,
    onOpenPalette,
    onOpenDock,
    onApproveStarter,
    onRefresh,
    onToast,
    onLocalPulse,
    onNavigate,
    onRequestFaucet,
    onDecideApproval,
    onInspectDeal,
    onInspectPeer,
    onInspectReceipt
  }: Props = $props()

  let composerMode = $state<'buy' | 'sell'>('buy')
  let composerText = $state('')
  let composerDomain = $state('')
  let composerSats = $state('100')
  let composerEl = $state<HTMLTextAreaElement | null>(null)
  let showRates = $state(false)

  $effect(() => {
    buyInputEl = composerEl
    sellInputEl = composerEl
  })

  function pickBuy(domain: string, priceSats: number, hint?: string) {
    composerMode = 'buy'
    composerDomain = domain
    composerSats = String(Math.max(1, priceSats || 100))
    if (!composerText.trim()) composerText = hint ? hint.slice(0, 120) : `Latest verified #${domain} facts`
    composerEl?.focus()
  }

  function pickSell(domain: string, rewardSats: number, hint?: string) {
    composerMode = 'sell'
    composerDomain = domain
    composerSats = String(Math.max(1, rewardSats || 50))
    if (hint && !composerText.trim()) composerText = ''
    composerEl?.focus()
  }

  let lastPrefillSeq = 0
  $effect(() => {
    if (prefillBuy && prefillBuy.seq !== lastPrefillSeq) {
      lastPrefillSeq = prefillBuy.seq
      pickBuy(prefillBuy.domain, prefillBuy.sats)
    }
  })

  const q = $derived(searchQuery.trim().toLowerCase())
  const pendingApprovals = $derived(s.automation?.pending ?? [])
  const standingOrders = $derived(
    (s.automation?.standingOrders ?? []).filter(
      (o) => !q || `${(o.domains ?? []).join(' ')} ${o.query ?? ''}`.toLowerCase().includes(q)
    )
  )
  const sellerPolicyReady = $derived(
    (s.settings?.policies ?? []).some((p) => p.active && !p.revokedAt && (p.policy?.roles ?? []).includes('seller'))
  )
  const killSwitchOn = $derived(Boolean(s.autonomy?.killSwitch))
  const watchdogPaused = $derived(Boolean(s.autonomy?.watchdog?.spendPaused))
  const hasRates = $derived((s.ticker?.rows?.length ?? 0) > 0)

  async function resumeSpendGuard() {
    if (killSwitchOn) {
      const r = await operatorFetch('POST', '/v1/automation/kill', { enabled: false }, 'Resume autonomous trading')
      if (r && r.ok) {
        onToast('Trading resumed ✓')
        await onRefresh()
      }
      return
    }
    if (watchdogPaused) {
      const r = await operatorFetch('POST', '/v1/autonomy/reset', {}, 'Reset safety watchdog')
      if (r && r.ok) {
        onToast('Safety watchdog reset ✓')
        await onRefresh()
      }
    }
  }

  const bounties = $derived(
    (s.net.bounties ?? []).filter((b) => !q || `${b.domain} ${b.question}`.toLowerCase().includes(q))
  )
  const demand = $derived(
    (s.net.unmatchedWants ?? []).filter((u) => !q || `${u.domain} ${u.query}`.toLowerCase().includes(q))
  )
  const liveWants = $derived(
    (s.marketTape ?? [])
      .filter((e) => e.kind === 'want' && !demand.some((u) => u.wantId === e.id))
      .filter((e) => !q || `${(e.domains ?? []).join(' ')} ${e.summary ?? ''}`.toLowerCase().includes(q))
      .slice(0, 8)
  )
  const listings = $derived(
    (s.market ?? []).filter((m) => !q || `${m.shard} ${m.domains.join(' ')}`.toLowerCase().includes(q))
  )
  const peers = $derived(
    (s.net.peers ?? []).filter((p) => !q || `${p.handle ?? ''} ${p.pub} ${(p.sellDomains ?? []).join(' ')}`.toLowerCase().includes(q))
  )
  const deals = $derived(
    (s.automation?.deals ?? []).filter((d) => !q || `${d.shard ?? ''} ${d.cause} ${d.deliveredText ?? ''} ${d.to}`.toLowerCase().includes(q))
  )
  const paidReceipts = $derived(
    (s.receipts.list ?? [])
      .filter((r) => (r.sats ?? 0) > 0)
      .filter((r) => !q || `${r.shards.join(' ')} ${r.answer ?? ''}`.toLowerCase().includes(q))
      .slice(0, 6)
  )
</script>

<div class="mhome">
  <MarketHomeTopBar
    {searchQuery}
    sats={s.treasury.sats}
    network={s.network}
    {faucetBusy}
    {showRates}
    {hasRates}
    {pendingApprovals}
    {onSearch}
    {onOpenPalette}
    onToggleRates={() => (showRates = !showRates)}
    {onRequestFaucet}
    {onNavigate}
    {onDecideApproval}
  />

  {#if killSwitchOn || watchdogPaused}
    <div class="guard-banner" role="alert">
      <span>
        <b>{killSwitchOn ? 'Trading paused' : 'Safety pause active'}:</b>
        {killSwitchOn ? 'Autonomous buying and selling are turned off.' : (s.autonomy?.watchdog?.pausedReason || 'Safety breaker tripped.')}
      </span>
      <button class="guard-btn" onclick={() => void resumeSpendGuard()}>
        {killSwitchOn ? 'Resume' : 'Reset'}
      </button>
    </div>
  {/if}

  <QuickstartStrip
    {s}
    {dockedApps}
    {onOpenDock}
    {onNavigate}
    {onApproveStarter}
    {onRequestFaucet}
  />

  <!-- 1. SIGNATURE HONEYCOMB HERO (BAMK.FI Pitch-Black Precision) -->
  <MarketPulse {s} {live} {pulse} onPickBuy={pickBuy} onPickSell={pickSell} />

  <!-- Optional Standardized Rates Table (1-click disclosure, zero default bloat) -->
  {#if showRates}
    <CommodityTicker ticker={s.ticker} onPickBuy={pickBuy} />
  {/if}

  <!-- 2. UNIFIED TWETCH-STYLE COMPOSER -->
  <MarketComposer
    mode={composerMode}
    bind:text={composerText}
    bind:domain={composerDomain}
    bind:sats={composerSats}
    bind:inputEl={composerEl}
    funded={s.treasury.funded}
    {sellerPolicyReady}
    onModeChange={(m) => {
      composerMode = m
      if (m === 'sell' && composerSats === '100') composerSats = '50'
      else if (m === 'buy' && composerSats === '50') composerSats = '100'
    }}
    {onRefresh}
    {onToast}
    {onLocalPulse}
  />

  <!-- 3. SINGLE CLEAN FILTERABLE FEED STREAM -->
  <MarketFeed
    funded={s.treasury.funded}
    {sellerPolicyReady}
    claimable={s.claimable ?? []}
    {standingOrders}
    {bounties}
    {demand}
    {liveWants}
    {listings}
    {peers}
    {deals}
    {paidReceipts}
    {onRefresh}
    {onToast}
    {onLocalPulse}
    onPickBuy={pickBuy}
    onPickSell={pickSell}
    {onInspectPeer}
    {onInspectDeal}
    {onInspectReceipt}
  />
</div>

<style>
  .mhome {
    display: flex;
    flex-direction: column;
    min-height: 100vh;
    background: #000000;
  }
  .guard-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.6rem 1.25rem;
    background: rgb(255 77 79 / 10%);
    border-bottom: 1px solid rgb(255 77 79 / 35%);
    font-size: 0.8rem;
    color: #ffd6d6;
  }
  .guard-btn {
    background: var(--bad);
    color: #ffffff;
    border: 0;
    border-radius: 999px;
    padding: 0.28rem 0.78rem;
    font: inherit;
    font-size: 0.74rem;
    font-weight: 800;
    cursor: pointer;
    flex-shrink: 0;
  }
</style>
