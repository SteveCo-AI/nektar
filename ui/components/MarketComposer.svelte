<script lang="ts">
  import type { MarketTapeEvent } from '../lib/types'
  import { postJSON } from '../lib/api'
  import { fmtSats } from '../lib/format'
  import { fetchTopicPills, type TopicPill } from './MarketHomeHelpers'

  interface Props {
    mode: 'buy' | 'sell'
    text?: string
    domain?: string
    sats?: string
    funded: boolean
    sellerPolicyReady: boolean
    inputEl?: HTMLTextAreaElement | null
    onModeChange: (m: 'buy' | 'sell') => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onLocalPulse: (event: string, tape?: MarketTapeEvent) => void
  }

  let {
    mode,
    text = $bindable(''),
    domain = $bindable(''),
    sats = $bindable('100'),
    funded,
    sellerPolicyReady,
    inputEl = $bindable(null),
    onModeChange,
    onRefresh,
    onToast,
    onLocalPulse
  }: Props = $props()

  let busy = $state(false)
  let stage = $state('')
  let inferredPills = $state<TopicPill[]>([])

  $effect(() => {
    const h = text.trim()
    if (h.length < 3) {
      inferredPills = []
      return
    }
    let cancelled = false
    const t = setTimeout(async () => {
      try {
        const res = await fetchTopicPills(h)
        if (!cancelled) inferredPills = res
      } catch {}
    }, 280)
    return () => {
      cancelled = true
      clearTimeout(t)
    }
  })

  async function submit() {
    const body = text.trim()
    if (!body || busy) return
    busy = true
    stage = ''
    try {
      const inferred = inferredPills.map((p) => p.domainTag).filter(Boolean)
      const cleanDom = domain.trim().replace(/^#/, '')
      const amount = Math.max(1, Math.floor(Number(sats) || (mode === 'buy' ? 100 : 50)))

      if (mode === 'buy') {
        const domains = cleanDom ? [cleanDom, ...inferred.filter((d) => d !== cleanDom)] : inferred.length > 0 ? inferred : ['general']
        onLocalPulse('tool:want', {
          id: `local-buy-${Date.now()}`,
          kind: 'want',
          side: 'buy',
          domains,
          summary: body.slice(0, 120),
          sats: amount,
          status: 'open',
          isSelf: true,
          at: Date.now()
        })
        const res = await postJSON<{ status?: string; priceSats?: number }>('/v1/tools/want', {
          domains,
          question: body,
          maxSats: amount
        })
        if (!res.ok) {
          onToast(res.data.error ?? `Request failed (${res.status})`, true)
          return
        }
        const st = res.data.status ?? ''
        if (st === 'settled') {
          text = ''
          domain = ''
          onLocalPulse('deal_settled', {
            id: `local-clear-${Date.now()}`,
            kind: 'deal',
            side: 'clear',
            domains,
            summary: body.slice(0, 120),
            sats: res.data.priceSats ?? amount,
            status: 'settled',
            isSelf: true,
            at: Date.now()
          })
          onToast('Bought & verified ✓')
        } else if (st === 'approval_pending') {
          text = ''
          domain = ''
          onToast(res.data.error ?? 'Waiting for approval')
        } else if (st === 'watching') {
          text = ''
          domain = ''
          onToast('Request posted · watching market ✓')
        } else if (st === 'expired' || st === 'failed') {
          onToast(res.data.error ?? 'No matching offers yet — widen topic or price', true)
        } else {
          text = ''
          domain = ''
          onToast('Request posted ✓')
        }
        await onRefresh()
        return
      }

      const topic = cleanDom || inferredPills[0]?.shardSlug || 'notes'
      const domains = cleanDom ? [cleanDom, ...inferred.filter((d) => d !== cleanDom)] : inferred.length > 0 ? inferred : [topic]
      stage = funded ? 'Anchoring…' : 'Saving…'
      const res = await postJSON<{ anchorTxid?: string }>('/v1/remember', {
        shard: topic,
        text: body,
        autoAnchor: funded
      })
      if (!res.ok) {
        onToast(res.data.error ?? `Save failed (${res.status})`, true)
        return
      }

      stage = 'Listing…'
      const sellRes = await postJSON<{ quotingReady?: boolean; blockedReasons?: string[] }>('/v1/tools/sell', {
        shard: topic,
        domains,
        priceSats: amount,
        description: body.slice(0, 140)
      })
      if (!sellRes.ok) {
        onToast(sellRes.data.error ?? `Listing failed (${sellRes.status})`, true)
        await onRefresh()
        return
      }

      onLocalPulse('tool:sell', {
        id: `local-sell-${Date.now()}`,
        kind: 'offer',
        side: 'sell',
        domains,
        summary: body.slice(0, 120),
        sats: amount,
        shard: topic,
        status: sellRes.data.quotingReady === false ? 'pending' : 'listed',
        isSelf: true,
        at: Date.now()
      })
      text = ''
      domain = ''
      const blocked = (sellRes.data.blockedReasons ?? []).filter(Boolean)
      if (sellRes.data.quotingReady === false || blocked.length > 0 || !sellerPolicyReady) {
        onToast(`Listed #${topic} · enable Seller policy in Settings to auto-quote`, true)
      } else {
        onToast(`Listed #${topic} · ${fmtSats(amount)} sats ✓`)
      }
      await onRefresh()
    } catch (e) {
      onToast(String(e), true)
    } finally {
      busy = false
      stage = ''
    }
  }
</script>

<section class="composer" class:buy={mode === 'buy'} class:sell={mode === 'sell'}>
  <div class="comp-top">
    <div class="mode-seg" role="tablist" aria-label="Trade side">
      <button
        type="button"
        role="tab"
        aria-selected={mode === 'buy'}
        class="mbtn"
        class:on-buy={mode === 'buy'}
        onclick={() => onModeChange('buy')}
      >
        <span class="dot buy"></span> Buy
      </button>
      <button
        type="button"
        role="tab"
        aria-selected={mode === 'sell'}
        class="mbtn"
        class:on-sell={mode === 'sell'}
        onclick={() => onModeChange('sell')}
      >
        <span class="dot sell"></span> Sell
      </button>
    </div>
    <span class="hint-kbd">⌘↵</span>
  </div>

  <textarea
    bind:this={inputEl}
    bind:value={text}
    rows="2"
    placeholder={mode === 'buy'
      ? 'Ask for verified knowledge or post a satoshi bounty…'
      : 'Post verified knowledge to anchor & sell for sats…'}
    disabled={busy}
    onkeydown={(e) => {
      if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
        e.preventDefault()
        void submit()
      }
    }}
  ></textarea>

  <div class="comp-foot">
    <div class="opts">
      <label class="chip">
        <input class="num" type="number" min="1" bind:value={sats} aria-label="Satoshis" />
        <span>sats</span>
      </label>
      <label class="chip topic">
        <span>#</span>
        <input bind:value={domain} placeholder="topic" aria-label="Topic" />
      </label>
    </div>

    <button
      type="button"
      class="cta"
      class:buy={mode === 'buy'}
      class:sell={mode === 'sell'}
      disabled={busy || !text.trim()}
      onclick={() => void submit()}
    >
      {#if busy}
        {stage || '…'}
      {:else if mode === 'buy'}
        Buy · {fmtSats(Math.max(1, Math.floor(Number(sats) || 100)))}s
      {:else}
        Sell · {fmtSats(Math.max(1, Math.floor(Number(sats) || 50)))}s
      {/if}
    </button>
  </div>
</section>

<style>
  .composer {
    padding: 0.95rem 1.25rem;
    border-bottom: 1px solid var(--line);
    background: #000000;
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .comp-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .mode-seg {
    display: inline-flex;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 999px;
    padding: 2px;
    gap: 2px;
  }
  .mbtn {
    display: inline-flex;
    align-items: center;
    gap: 0.38rem;
    background: none;
    border: 0;
    border-radius: 999px;
    padding: 0.28rem 0.78rem;
    color: var(--mut);
    font: inherit;
    font-size: 0.78rem;
    font-weight: 700;
    cursor: pointer;
    transition: background 0.14s, color 0.14s;
  }
  .mbtn.on-buy { background: rgb(46 229 141 / 14%); color: var(--ok); }
  .mbtn.on-sell { background: rgb(247 153 27 / 16%); color: var(--amber); }
  .dot { width: 6.5px; height: 6.5px; border-radius: 50%; }
  .dot.buy { background: var(--ok); }
  .dot.sell { background: var(--amber); }
  .hint-kbd {
    font-family: ui-monospace, monospace;
    font-size: 0.7rem;
    color: var(--mut2);
  }
  textarea {
    width: 100%;
    background: transparent;
    border: 0;
    color: #ffffff;
    font: inherit;
    font-size: 1rem;
    line-height: 1.48;
    resize: none;
    outline: none;
    padding: 0.1rem 0;
  }
  textarea::placeholder { color: var(--mut2); }
  .comp-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.6rem;
    flex-wrap: wrap;
    padding-top: 0.5rem;
    border-top: 1px solid var(--line);
  }
  .opts { display: flex; align-items: center; gap: 0.45rem; }
  .chip {
    display: inline-flex;
    align-items: center;
    gap: 0.25rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 999px;
    padding: 0.26rem 0.68rem;
    font-size: 0.78rem;
    color: var(--mut);
  }
  .chip:focus-within { border-color: var(--line2); }
  .chip input {
    background: transparent;
    border: 0;
    color: #ffffff;
    font: inherit;
    font-size: 0.8rem;
    font-weight: 700;
    outline: none;
  }
  .chip .num {
    width: 50px;
    font-family: ui-monospace, monospace;
    font-variant-numeric: tabular-nums;
  }
  .chip.topic input { width: 82px; }
  .cta {
    border: 0;
    border-radius: 999px;
    padding: 0.48rem 1.15rem;
    font: inherit;
    font-size: 0.82rem;
    font-weight: 800;
    letter-spacing: -0.01em;
    cursor: pointer;
    transition: filter 0.14s, transform 0.1s;
    font-variant-numeric: tabular-nums;
  }
  .cta.buy { background: var(--ok); color: #000000; }
  .cta.sell { background: var(--amber); color: #000000; }
  .cta:hover:not(:disabled) { filter: brightness(1.08); }
  .cta:active:not(:disabled) { transform: scale(0.98); }
  .cta:disabled { opacity: 0.32; cursor: default; }
</style>
