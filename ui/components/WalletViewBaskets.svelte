<script lang="ts">
  import type { AssetBasketSummary } from '../lib/types'
  import { fmtSats, shortHash } from '../lib/format'

  interface Props {
    baskets: AssetBasketSummary[]
  }

  let { baskets }: Props = $props()

  let expandedBasket = $state<string>('')
  let showEmpty = $state(false)

  const activeBaskets = $derived(baskets.filter((b) => b.count > 0))
  const emptyBaskets = $derived(baskets.filter((b) => b.count === 0))
  const visibleBaskets = $derived(showEmpty ? baskets : activeBaskets)
</script>

{#if baskets.length > 0}
  <section class="baskets-sec">
    <div class="baskets-head">
      <div class="section-lbl">Locked Assets</div>
      {#if emptyBaskets.length > 0}
        <button type="button" class="empty-toggle" onclick={() => (showEmpty = !showEmpty)}>
          {showEmpty ? 'Hide empty' : `+ ${emptyBaskets.length} empty`}
        </button>
      {/if}
    </div>
    <div class="baskets-sub">On-chain anchors kept separate from spendable cash (1 sat / memory)</div>
    {#if visibleBaskets.length > 0}
      <div class="basket-list">
        {#each visibleBaskets as b (b.basket)}
          <button
            class="basket-card"
            class:open={expandedBasket === b.basket}
            onclick={() => (expandedBasket = expandedBasket === b.basket ? '' : b.basket)}
          >
            <div class="brow">
              <div class="bmeta">
                <b>{b.title}</b>
                <span class="bdesc">{b.description}</span>
              </div>
              <div class="bstat">
                <span class="bcnt">{b.count}</span>
                <span class="bsats">{fmtSats(b.totalSats)} sats</span>
              </div>
            </div>
          </button>
          {#if expandedBasket === b.basket && b.items.length > 0}
            <div class="bitems">
              {#each b.items as item}
                <div class="bitem">
                  <div class="bitem-l">
                    {#if item.meta?.shard}
                      <b>#{String(item.meta.shard)}</b>
                      <span class="mut">batch #{String(item.meta.n ?? 0)} · {String(item.meta.size ?? 0)} frags</span>
                    {:else if item.meta?.kind}
                      <b>{String(item.meta.kind)}</b>
                      <span class="mut">{shortHash(item.outpoint, 10, 6)}</span>
                    {:else}
                      <code class="bcode">{shortHash(item.outpoint, 10, 6)}</code>
                    {/if}
                  </div>
                  <div class="bitem-r">{fmtSats(item.satoshis)} sats</div>
                </div>
              {/each}
            </div>
          {/if}
        {/each}
      </div>
    {/if}
  </section>
{/if}

<style>
  .baskets-head {
    display: flex; align-items: center; justify-content: space-between;
    padding: 0.95rem 1.25rem 0.2rem;
  }
  .section-lbl {
    font-size: 0.72rem; font-weight: 700;
    letter-spacing: 0.06em; text-transform: uppercase; color: var(--mut2);
  }
  .empty-toggle {
    background: none; border: 0; color: var(--mut2); font: inherit;
    font-size: 0.72rem; font-weight: 600; cursor: pointer; padding: 0;
  }
  .empty-toggle:hover { color: #ffffff; }
  .baskets-sub {
    padding: 0 1.25rem 0.7rem; font-size: 0.74rem; color: var(--mut); line-height: 1.35;
  }
  .mut { color: var(--mut); font-size: 0.76rem; }
  .baskets-sec { border-bottom: 1px solid var(--line); padding-bottom: 0.9rem; }
  .basket-list { display: grid; gap: 0.45rem; padding: 0 1.15rem; }
  .basket-card {
    text-align: left; background: var(--surf); border: 1px solid var(--line);
    border-radius: 12px; padding: 0.7rem 0.85rem; cursor: pointer; color: inherit; font: inherit;
    transition: border-color 0.14s;
  }
  .basket-card:hover, .basket-card.open { border-color: var(--amber); }
  .brow { display: flex; align-items: center; justify-content: space-between; gap: 0.6rem; }
  .bmeta { display: flex; flex-direction: column; gap: 0.16rem; min-width: 0; }
  .bmeta b { font-size: 0.86rem; color: #ffffff; }
  .bcode { font-size: 0.72rem; color: var(--amber); font-family: ui-monospace, SFMono-Regular, Menlo, monospace; }
  .bstat { text-align: right; display: flex; flex-direction: column; align-items: flex-end; flex-shrink: 0; }
  .bcnt { font-size: 0.94rem; font-weight: 800; color: #ffffff; font-variant-numeric: tabular-nums; }
  .bsats { font-size: 0.72rem; color: var(--mut); }
  .bdesc { font-size: 0.74rem; color: var(--mut); }
  .bitems {
    margin: -0.2rem 0 0.25rem; padding: 0.5rem 0.8rem; border-radius: 10px;
    background: #000000; border: 1px solid var(--line); display: grid; gap: 0.4rem;
  }
  .bitem { display: flex; align-items: center; justify-content: space-between; gap: 0.5rem; font-size: 0.78rem; }
  .bitem-l { display: flex; flex-direction: column; min-width: 0; }
  .bitem-r { font-weight: 700; color: #ffffff; white-space: nowrap; }
</style>
