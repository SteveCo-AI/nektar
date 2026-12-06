<script module lang="ts">
  export type WalletAction = {
    txid?: string
    satoshis?: number
    status?: string
    description?: string
    isOutgoing?: boolean
    labels?: string[]
  }
</script>

<script lang="ts">
  import { fmtSats, shortHash } from '../lib/format'

  interface Props {
    actions: WalletAction[]
    network: string
    isDesktopCustody: boolean
  }

  let { actions, network, isDesktopCustody }: Props = $props()

  let agentFilter = $state<string>('all')
  let showInternal = $state(false)

  function isInternalTx(a: WalletAction): boolean {
    const d = (a.description ?? '').toLowerCase()
    const lbls = a.labels ?? []
    return (
      d.includes('fuel fan-out') ||
      d.includes('fuel pool') ||
      d.includes('absorb funding') ||
      lbls.includes('absorb') ||
      lbls.includes('fuel')
    )
  }

  const internalCount = $derived(actions.filter(isInternalTx).length)

  const availableAgents = $derived.by(() => {
    const set = new Set<string>()
    for (const a of actions) {
      for (const lbl of a.labels ?? []) {
        if (lbl.startsWith('agent:') && lbl.length > 6) {
          set.add(lbl.slice(6))
        }
      }
    }
    return Array.from(set).sort()
  })

  const filteredActions = $derived.by(() => {
    let list = showInternal ? actions : actions.filter((a) => !isInternalTx(a))
    if (agentFilter === 'all') return list
    const want = `agent:${agentFilter}`
    return list.filter((a) => (a.labels ?? []).includes(want))
  })

  function explorerTxUrl(txid: string): string {
    if (!txid) return ''
    if (network === 'main') return `https://whatsonchain.com/tx/${txid}`
    if (network === 'testnet') return `https://test.whatsonchain.com/tx/${txid}`
    return ''
  }

  function formatDescription(desc?: string, isOutgoing?: boolean): string {
    if (!desc) return isOutgoing ? 'Sent BSV' : 'Received BSV'
    const normalized = desc.replace(/\bAnchor shard\b/i, 'Anchor memory')
    if (normalized === 'fuel fan-out') return 'Nektar · Fuel pool split (internal)'
    return normalized
  }
</script>

<div class="wallet-right">
  <div class="act-head">
    <div class="section-lbl">
      Activity {#if isDesktopCustody}<span class="sync-tag">· synced with BSV Desktop</span>{/if}
    </div>
    <div class="agent-pills">
      {#if internalCount > 0}
        <button class="apill" class:on={showInternal} onclick={() => (showInternal = !showInternal)}>
          {showInternal ? 'Hide internal' : `+ ${internalCount} internal`}
        </button>
      {/if}
      {#if availableAgents.length > 0}
        <button class="apill" class:on={agentFilter === 'all'} onclick={() => (agentFilter = 'all')}>All</button>
        {#each availableAgents as ag}
          <button class="apill" class:on={agentFilter === ag} onclick={() => (agentFilter = ag)}>{ag}</button>
        {/each}
      {/if}
    </div>
  </div>
  {#each filteredActions as a}
    {@const tx = a.txid || ''}
    {@const url = explorerTxUrl(tx)}
    <div class="txrow">
      <div class="txico" class:out={a.isOutgoing}>{a.isOutgoing ? '↑' : '↓'}</div>
      <div class="txl">
        <b>{formatDescription(a.description, a.isOutgoing)}</b>
        <span class="mut">
          {a.status || 'settled'}
          {#if tx}
            · {#if url}<a class="txlink" href={url} target="_blank" rel="noreferrer">{shortHash(tx, 8, 6)}</a>{:else}{shortHash(tx, 8, 6)}{/if}
          {/if}
        </span>
      </div>
      <div class="amt" class:out={a.isOutgoing}>
        {a.isOutgoing ? '-' : '+'}{fmtSats(Math.abs(a.satoshis ?? 0))} sats
      </div>
    </div>
  {:else}
    <div class="empty">
      <p>No Nektar transactions yet</p>
      <small>
        {#if isDesktopCustody}
          Anchor a memory or trade knowledge — transactions signed by BSV Desktop appear here live.
        {:else}
          Send funds to your deposit address on the left (or tap <b>Receive</b> for QR / TxID import) to fund anchoring &amp; trades.
        {/if}
      </small>
    </div>
  {/each}
</div>

<style>
  .wallet-right {
    display: flex;
    flex-direction: column;
    min-width: 0;
  }
  .section-lbl {
    padding: 0.95rem 1.15rem 0.55rem; font-size: 14px; font-weight: 600; color: var(--ink);
  }
  .txrow {
    display: flex; align-items: center; gap: 0.8rem; padding: 0.8rem 1.15rem;
    border-top: 1px solid var(--line);
  }
  .txico {
    width: 32px; height: 32px; border-radius: 50%; flex-shrink: 0;
    display: grid; place-items: center; font-size: 13px; font-weight: 700;
    background: var(--ok-soft); color: var(--ok);
  }
  .txico.out { background: var(--bg); color: var(--mut); border: 1px solid var(--line); }
  .txl { flex: 1; min-width: 0; display: grid; gap: 2px; }
  .txl b { font-size: var(--text-body); font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .amt { font-weight: 600; font-size: var(--text-sm); color: var(--ok); font-variant-numeric: tabular-nums; white-space: nowrap; }
  .amt.out { color: var(--ink); }
  .mut { color: var(--mut2); font-size: 12px; }
  .empty { padding: 3rem 1.5rem; text-align: center; color: var(--mut); border-top: 1px solid var(--line); }
  .empty p { margin: 0 0 0.3rem; color: var(--ink); font-size: var(--text-body); font-weight: 600; }
  .act-head { display: flex; align-items: center; justify-content: space-between; gap: 0.6rem; flex-wrap: wrap; padding-right: 1rem; }
  .sync-tag { color: var(--ok); font-weight: 500; font-size: 12.5px; }
  .agent-pills { display: flex; gap: 0.3rem; padding-top: 0.4rem; }
  .apill {
    background: var(--bg); border: 1px solid var(--line); color: var(--mut);
    border-radius: 7px; padding: 0.2rem 0.55rem; font: inherit; font-size: 12px; font-weight: 500; cursor: pointer;
  }
  .apill.on { border-color: var(--amber); color: var(--amber); background: var(--amber-soft); }
  .txlink { color: var(--amber); text-decoration: none; }
  .txlink:hover { text-decoration: underline; }
</style>
