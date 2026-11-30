<script lang="ts">
  import type {
    BountyInfo,
    ClaimableMatch,
    DealFeedEntry,
    ListedShard,
    MarketTapeEvent,
    PeerInfo,
    Receipt,
    StandingOrderSummary,
    UnmatchedWant
  } from '../lib/types'
  import { operatorFetch } from '../lib/api'
  import { agoMs, fmtSats } from '../lib/format'
  import MarketClaimSheet from './MarketClaimSheet.svelte'

  type FeedFilter = 'all' | 'requests' | 'offers' | 'settled'

  interface Props {
    funded: boolean
    sellerPolicyReady: boolean
    claimable: ClaimableMatch[]
    standingOrders: StandingOrderSummary[]
    bounties: BountyInfo[]
    demand: UnmatchedWant[]
    liveWants: MarketTapeEvent[]
    listings: ListedShard[]
    peers: PeerInfo[]
    deals: DealFeedEntry[]
    paidReceipts: Receipt[]
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onLocalPulse: (event: string, tape?: MarketTapeEvent) => void
    onPickBuy: (domain: string, sats: number, hint?: string) => void
    onPickSell: (domain: string, sats: number, hint?: string) => void
    onInspectPeer: (p: PeerInfo) => void
    onInspectDeal: (d: DealFeedEntry) => void
    onInspectReceipt: (r: Receipt) => void
  }

  let {
    funded,
    sellerPolicyReady,
    claimable,
    standingOrders,
    bounties,
    demand,
    liveWants,
    listings,
    peers,
    deals,
    paidReceipts,
    onRefresh,
    onToast,
    onLocalPulse,
    onPickBuy,
    onPickSell,
    onInspectPeer,
    onInspectDeal,
    onInspectReceipt
  }: Props = $props()

  let filter = $state<FeedFilter>('all')
  let openMenu = $state('')
  let cancellingOrder = $state('')
  let activeClaim = $state<ClaimableMatch | null>(null)

  const reqCount = $derived(standingOrders.length + bounties.length + demand.length + liveWants.length)
  const offerCount = $derived(claimable.length + listings.length + peers.length)
  const settledCount = $derived(deals.length + paidReceipts.length)
  const totalCount = $derived(reqCount + offerCount + settledCount)

  const showReq = $derived(filter === 'all' || filter === 'requests')
  const showOffers = $derived(filter === 'all' || filter === 'offers')
  const showSettled = $derived(filter === 'all' || filter === 'settled')

  async function cancelStanding(orderId: string) {
    cancellingOrder = orderId
    try {
      const r = await operatorFetch('DELETE', `/v1/market/standing/${encodeURIComponent(orderId)}`, undefined, 'Cancel standing request')
      if (r && r.ok) {
        onToast('Request cancelled')
        await onRefresh()
      }
    } finally {
      cancellingOrder = ''
    }
  }

  async function toggleListing(shard: string, active: boolean) {
    openMenu = ''
    const r = await operatorFetch('PATCH', `/v1/market/listings/${encodeURIComponent(shard)}`, { active }, 'Update listing')
    if (r && r.ok) {
      onToast(active ? `Resumed #${shard}` : `Paused #${shard}`)
      await onRefresh()
    }
  }

  async function removeListing(shard: string) {
    openMenu = ''
    const r = await operatorFetch('DELETE', `/v1/market/listings/${encodeURIComponent(shard)}`, undefined, `Remove #${shard}`)
    if (r && r.ok) {
      onToast(`Removed #${shard}`)
      await onRefresh()
    }
  }
</script>

<section class="feed-wrap" aria-label="Market stream">
  <div class="ftabs" role="tablist">
    <button type="button" role="tab" aria-selected={filter === 'all'} class="ftab" class:on={filter === 'all'} onclick={() => (filter = 'all')}>
      All <span>{totalCount}</span>
    </button>
    <button type="button" role="tab" aria-selected={filter === 'requests'} class="ftab" class:on={filter === 'requests'} onclick={() => (filter = 'requests')}>
      Requests <span>{reqCount}</span>
    </button>
    <button type="button" role="tab" aria-selected={filter === 'offers'} class="ftab" class:on={filter === 'offers'} onclick={() => (filter = 'offers')}>
      Offers <span>{offerCount}</span>
    </button>
    <button type="button" role="tab" aria-selected={filter === 'settled'} class="ftab" class:on={filter === 'settled'} onclick={() => (filter = 'settled')}>
      Settled <span>{settledCount}</span>
    </button>
  </div>

  <div class="stream">
    {#if showOffers}
      {#each claimable.slice(0, 3) as c (c.id)}
        <button type="button" class="post claim-post" onclick={() => (activeClaim = c)}>
          <div class="p-head">
            <span class="pdot amber"></span>
            <span class="ptopic amber">#{c.domain || c.matchShard}</span>
            <span class="pmeta">Matched in your brain</span>
            <span class="sat-btn amber">Claim +{fmtSats(c.rewardSats || 50)}s →</span>
          </div>
          <p class="p-body">{c.question}</p>
        </button>
      {/each}
    {/if}

    {#if showReq}
      {#each standingOrders as so (so.orderId)}
        {@const dom = (so.domains?.[0] || 'general').replace(/^#/, '')}
        <article class="post">
          <div class="p-head">
            <span class="pdot ok"></span>
            <span class="ptopic ok">#{dom}</span>
            <span class="pmeta">Watching · ≤{fmtSats(so.maxSats)}s</span>
            <button
              type="button"
              class="x-act"
              disabled={cancellingOrder === so.orderId}
              onclick={() => void cancelStanding(so.orderId)}
              aria-label="Cancel request"
            >
              {cancellingOrder === so.orderId ? '…' : 'Cancel'}
            </button>
          </div>
          {#if so.query}
            <p class="p-body">{so.query}</p>
          {/if}
        </article>
      {/each}

      {#each bounties as b (b.id)}
        <article class="post">
          <div class="p-head">
            <span class="pdot ok"></span>
            <span class="ptopic ok">#{b.domain}</span>
            <button type="button" class="sat-btn amber" onclick={() => onPickSell(b.domain, b.rewardSats, b.question)}>
              Sell +{fmtSats(b.rewardSats)}s
            </button>
          </div>
          <p class="p-body">{b.question}</p>
        </article>
      {/each}

      {#each demand as uw (uw.wantId)}
        <article class="post">
          <div class="p-head">
            <span class="pdot ok"></span>
            <span class="ptopic ok">#{uw.domain}</span>
            <button type="button" class="sat-btn amber" onclick={() => onPickSell(uw.domain, uw.maxSats, uw.query)}>
              Sell +{fmtSats(uw.maxSats)}s
            </button>
          </div>
          <p class="p-body">{uw.query || 'Verified facts requested'}</p>
        </article>
      {/each}

      {#each liveWants as w (w.id)}
        {@const dom = (w.domains?.[0] || 'general').replace(/^#/, '')}
        <article class="post">
          <div class="p-head">
            <span class="pdot ok"></span>
            <span class="ptopic ok">#{dom}</span>
            <button type="button" class="sat-btn amber" onclick={() => onPickSell(dom, w.sats, w.summary)}>
              Sell +{fmtSats(w.sats)}s
            </button>
          </div>
          <p class="p-body">{w.summary || 'Live buy request'}</p>
        </article>
      {/each}
    {/if}

    {#if showOffers}
      {#each listings as m (m.shard)}
        {@const warn = m.active === false ? 'Paused' : !sellerPolicyReady ? 'Policy needed' : !funded ? 'Unfunded' : ''}
        <article class="post">
          <div class="p-head">
            <span class="pdot amber"></span>
            <span class="ptopic amber">#{m.shard}</span>
            {#if warn}
              <span class="pmeta warn">{warn}</span>
            {:else if m.works > 0}
              <span class="pmeta">{m.works} sold</span>
            {:else}
              <span class="pmeta">Your listing</span>
            {/if}
            <span class="price-txt amber">{m.offers}</span>
            <div class="mwrap">
              <button
                type="button"
                class="more"
                onclick={() => (openMenu = openMenu === m.shard ? '' : m.shard)}
                aria-label="Listing options"
              >
                ···
              </button>
              {#if openMenu === m.shard}
                <div class="menu">
                  <button type="button" onclick={() => toggleListing(m.shard, m.active === false)}>
                    {m.active !== false ? 'Pause' : 'Resume'}
                  </button>
                  <button type="button" class="danger" onclick={() => removeListing(m.shard)}>Remove</button>
                </div>
              {/if}
            </div>
          </div>
        </article>
      {/each}

      {#each peers as p (p.pub)}
        {@const firstDom = (p.sellDomains?.[0] ?? '').replace(/^cluster:/, '')}
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
        <article class="post clickable" onclick={() => onInspectPeer(p)}>
          <div class="p-head">
            <span class="pdot"></span>
            <b class="peer-name">{p.handle || `${p.pub.slice(0, 10)}…`}</b>
            {#if firstDom}
              <span class="pmeta">#{firstDom}</span>
              <button
                type="button"
                class="sat-btn ok"
                onclick={(e) => {
                  e.stopPropagation()
                  onPickBuy(firstDom, 100)
                }}
              >
                Buy 100s
              </button>
            {/if}
          </div>
        </article>
      {/each}
    {/if}

    {#if showSettled}
      {#each deals as d (`${d.op}:${d.at}`)}
        {@const isSell = d.role === 'seller' || d.cause.startsWith('seller')}
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
        <article class="post clickable" onclick={() => onInspectDeal(d)}>
          <div class="p-head">
            <span class="pdot" class:ok={d.to === 'settled'} class:bad={d.to === 'failed'}></span>
            <span class="ptopic" class:amber={isSell} class:ok={!isSell}>
              {d.shard ? `#${d.shard}` : isSell ? 'Sale' : 'Purchase'}
            </span>
            <span class="pmeta">{agoMs(d.at)}</span>
            {#if d.priceSats}
              <span class="price-txt" class:amber={isSell} class:ok={!isSell}>
                {isSell ? '+' : '-'}{fmtSats(d.priceSats)}s
              </span>
            {/if}
          </div>
          <p class="p-body">{d.deliveredText || d.cause}</p>
        </article>
      {/each}

      {#each paidReceipts as r (`rcp:${r.seq}:${r.at ?? 0}`)}
        <!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_noninteractive_element_interactions -->
        <article class="post clickable" onclick={() => onInspectReceipt(r)}>
          <div class="p-head">
            <span class="pdot ok"></span>
            <span class="ptopic amber">{r.shards.length ? `#${r.shards[0]}` : 'Verified'}</span>
            <span class="pmeta">{agoMs(r.at)}</span>
            {#if r.sats}
              <span class="price-txt amber">+{fmtSats(r.sats)}s</span>
            {/if}
          </div>
          <p class="p-body">{r.answer || 'Verified answer'}</p>
        </article>
      {/each}
    {/if}

    {#if (filter === 'all' && totalCount === 0) || (filter === 'requests' && reqCount === 0) || (filter === 'offers' && offerCount === 0) || (filter === 'settled' && settledCount === 0)}
      <div class="empty">Nothing here yet — post a Buy request or Sell a verified fact above.</div>
    {/if}
  </div>

  <MarketClaimSheet
    match={activeClaim}
    onClose={() => (activeClaim = null)}
    {onRefresh}
    {onToast}
    {onLocalPulse}
  />
</section>

<style>
  .feed-wrap {
    display: flex;
    flex-direction: column;
    flex: 1;
  }
  .ftabs {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    padding: 0 1.25rem;
    border-bottom: 1px solid var(--line);
    background: #000000;
  }
  .ftab {
    position: relative;
    background: none;
    border: 0;
    color: var(--mut);
    font: inherit;
    font-size: 0.82rem;
    font-weight: 700;
    padding: 0.72rem 0.75rem;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.38rem;
    transition: color 0.14s;
  }
  .ftab:hover { color: #ffffff; }
  .ftab.on { color: #ffffff; }
  .ftab.on::after {
    content: '';
    position: absolute;
    left: 0.75rem;
    right: 0.75rem;
    bottom: 0;
    height: 2px;
    background: var(--amber);
    border-radius: 2px;
  }
  .ftab span {
    font-family: ui-monospace, monospace;
    font-size: 0.72rem;
    color: var(--mut2);
    font-variant-numeric: tabular-nums;
  }
  .stream {
    display: flex;
    flex-direction: column;
  }
  .post {
    width: 100%;
    text-align: left;
    background: #000000;
    border: 0;
    border-bottom: 1px solid var(--line);
    padding: 0.9rem 1.25rem;
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
    color: inherit;
    font: inherit;
    transition: background 0.12s;
  }
  .post:hover { background: var(--surf); }
  .post.clickable, .claim-post { cursor: pointer; }
  .claim-post {
    background: linear-gradient(90deg, rgb(247 153 27 / 7%), #000000 55%);
  }
  .p-head {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    min-width: 0;
  }
  .pdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .pdot.ok { background: var(--ok); }
  .pdot.amber { background: var(--amber); }
  .pdot.bad { background: var(--bad); }
  .ptopic {
    font-size: 0.86rem;
    font-weight: 800;
    letter-spacing: -0.01em;
    color: #ffffff;
  }
  .ptopic.ok { color: var(--ok); }
  .ptopic.amber { color: var(--amber); }
  .peer-name { font-size: 0.86rem; color: #ffffff; }
  .pmeta { font-size: 0.76rem; color: var(--mut); }
  .pmeta.warn { color: var(--amber); font-weight: 600; }
  .p-body {
    margin: 0;
    padding-left: 1.05rem;
    font-size: 0.88rem;
    line-height: 1.48;
    color: #d4d4d8;
    display: -webkit-box;
    -webkit-line-clamp: 2;
    line-clamp: 2;
    -webkit-box-orient: vertical;
    overflow: hidden;
  }
  .sat-btn {
    margin-left: auto;
    border-radius: 999px;
    padding: 0.24rem 0.72rem;
    font: inherit;
    font-size: 0.75rem;
    font-weight: 800;
    font-variant-numeric: tabular-nums;
    cursor: pointer;
    flex-shrink: 0;
    transition: background 0.14s, color 0.14s;
  }
  .sat-btn.amber {
    background: rgb(247 153 27 / 12%);
    border: 1px solid rgb(247 153 27 / 40%);
    color: var(--amber);
  }
  .sat-btn.amber:hover { background: var(--amber); color: #000000; }
  .sat-btn.ok {
    background: rgb(46 229 141 / 12%);
    border: 1px solid rgb(46 229 141 / 40%);
    color: var(--ok);
  }
  .sat-btn.ok:hover { background: var(--ok); color: #000000; }
  .price-txt {
    margin-left: auto;
    font-family: ui-monospace, monospace;
    font-size: 0.82rem;
    font-weight: 800;
    font-variant-numeric: tabular-nums;
  }
  .price-txt.amber { color: var(--amber); }
  .price-txt.ok { color: var(--ok); }
  .x-act {
    margin-left: auto;
    background: none;
    border: 1px solid var(--line2);
    border-radius: 999px;
    color: var(--mut);
    padding: 0.18rem 0.6rem;
    font: inherit;
    font-size: 0.72rem;
    font-weight: 600;
    cursor: pointer;
  }
  .x-act:hover { border-color: var(--ink); color: #ffffff; }
  .mwrap { position: relative; }
  .more {
    background: none;
    border: 0;
    color: var(--mut);
    font-weight: 700;
    cursor: pointer;
    padding: 0.1rem 0.35rem;
  }
  .menu {
    position: absolute;
    right: 0;
    top: 100%;
    z-index: 25;
    min-width: 118px;
    background: #0e0e11;
    border: 1px solid var(--line2);
    border-radius: 10px;
    padding: 0.28rem;
    box-shadow: 0 12px 28px rgb(0 0 0 / 75%);
    display: grid;
    gap: 0.12rem;
  }
  .menu button {
    background: none;
    border: 0;
    color: #ffffff;
    font: inherit;
    font-size: 0.78rem;
    text-align: left;
    padding: 0.42rem 0.6rem;
    border-radius: 7px;
    cursor: pointer;
  }
  .menu button:hover { background: var(--hover); }
  .menu button.danger { color: var(--bad); }
  .empty {
    padding: 3.2rem 1.25rem;
    text-align: center;
    color: var(--mut2);
    font-size: 0.86rem;
  }
</style>
