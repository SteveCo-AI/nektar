<script lang="ts">
  import type { DrawerTarget, PulseSignal, VerifyReceiptPayload } from '../lib/types'
  import { postJSON } from '../lib/api'
  import { agoMs, agoUnix, fmtSats, prettyMemoryName, shortHash } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    target: DrawerTarget
    pulse?: PulseSignal | null
    onOpenRepo?: (repo: string, path?: string) => void
    onToast: (msg: string, isErr?: boolean) => void
    onClose: () => void
  }

  let { target, pulse = null, onOpenRepo, onToast, onClose }: Props = $props()

  let proofData = $state<Record<string, unknown> | null>(null)
  let verifyData = $state<VerifyReceiptPayload | null>(null)
  let showProof = $state(false)
  let loading = $state(false)

  $effect(() => {
    const t = target
    proofData = null
    verifyData = null
    showProof = false
    if (!t) return
    if (t.kind === 'memory') {
      loading = true
      void postJSON('/v1/tools/prove', { shard: t.item.shard, seq: t.item.seq })
        .then((r) => {
          if (r.ok) proofData = r.data
        })
        .finally(() => (loading = false))
    } else if (t.kind === 'receipt') {
      const url = t.item.url || (t.item.token ? `/v1/verify/${encodeURIComponent(t.item.token)}` : '')
      if (url) {
        loading = true
        void fetch(url, { headers: { accept: 'application/json' } })
          .then((r) => (r.ok ? r.json() : null))
          .then((j) => {
            if (j) verifyData = j as VerifyReceiptPayload
          })
          .finally(() => (loading = false))
      }
    }
  })

  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && target) onClose()
  }

  async function copy(val: string, label: string) {
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast(`${label} copied`)
  }
</script>

<svelte:window onkeydown={onKey} />

{#if target}
  <div class="backdrop" role="presentation" onclick={onClose}></div>
  <aside class="drawer" aria-label="Details">
    <header class="dhead">
      <div class="dtitle-wrap">
        <h2>
          {#if target.kind === 'memory'}
            {prettyMemoryName(target.item.shard)}
          {:else if target.kind === 'receipt'}
            {(target.item.token ?? '').startsWith('nektarx1.') || verifyData?.kind === 'box' ? 'Box Receipt' : 'Memory Receipt'}
          {:else if target.kind === 'deal'}
            Deal
          {:else}
            {target.item.handle || 'Network peer'}
          {/if}
        </h2>
        {#if target.kind === 'receipt'}
          <span class="dsub">
            {(target.item.token ?? '').startsWith('nektarx1.') || verifyData?.kind === 'box'
              ? 'Signed WASM Box execution proof'
              : 'Signed proof an AI answer quoted your Memories'}
          </span>
        {:else if target.kind === 'memory'}
          <span class="dsub">Saved Memory entry</span>
        {/if}
      </div>
      <button type="button" class="close-btn" onclick={onClose} aria-label="Close">✕</button>
    </header>

    <div class="dbody">
      {#if target.kind === 'receipt'}
        {#if loading}
          <p class="mut">Verifying receipt…</p>
        {:else if verifyData}
          <ReceiptXRay
            data={verifyData}
            token={target.item.token ?? ''}
            verifyUrl={target.item.url ?? ''}
            compact
            onOpenSource={onOpenRepo ? (shard, path) => onOpenRepo(shard, path) : undefined}
            {onToast}
          />
        {:else}
          <p class="body-txt">{target.item.answer || 'Receipt details unavailable.'}</p>
          {#if target.item.shards.length > 0 && onOpenRepo}
            <div class="cite-pills">
              <span class="mut">From</span>
              {#each target.item.shards as sh}
                <button type="button" class="pill-btn" onclick={() => onOpenRepo(sh)}>
                  {prettyMemoryName(sh)} →
                </button>
              {/each}
            </div>
          {/if}
          {#if target.item.url}
            <button type="button" class="btn-sec" onclick={() => void copy(target.item.url, 'Verify URL')}>Copy verify link</button>
          {/if}
        {/if}
      {:else if target.kind === 'memory'}
        <div class="meta-line">
          <span class:ok={target.item.settled || Boolean(target.item.anchorTxid)}>
            {target.item.settled ? 'Anchored on-chain ✓' : target.item.anchorTxid ? 'Broadcast ✓' : 'Stored locally'}
          </span>
          {#if target.item.createdAt}<span>· {agoUnix(target.item.createdAt)}</span>{/if}
        </div>
        <div class="prose">{target.item.text}</div>

        <button type="button" class="proof-toggle" onclick={() => (showProof = !showProof)}>
          {showProof ? 'Hide cryptographic proof ▾' : 'Cryptographic proof ▸'}
        </button>
        {#if showProof}
          <dl class="kv mono">
            <dt>Memory</dt><dd>{target.item.shard} #{target.item.seq}</dd>
            {#if target.item.anchorTxid}<dt>Anchor TX</dt><dd>{shortHash(target.item.anchorTxid, 18, 10)}</dd>{/if}
            {#if target.item.commitHash}<dt>Commit</dt><dd>{shortHash(target.item.commitHash, 18, 10)}</dd>{/if}
            {#if target.item.hdp}<dt>Digest</dt><dd>{shortHash(target.item.hdp, 18, 10)}</dd>{/if}
          </dl>
          {#if proofData}
            <pre class="pre mono">{JSON.stringify(proofData, null, 2)}</pre>
          {/if}
        {/if}
      {:else if target.kind === 'deal'}
        <div class="meta-line">
          <strong>{target.item.role === 'seller' ? 'Sold Capsule' : 'Bought Capsule'}</strong>
          {#if target.item.priceSats}
            <span>· <strong class="num">{fmtSats(target.item.priceSats)} sats</strong></span>
          {/if}
          {#if target.item.at}<span>· {agoMs(target.item.at)}</span>{/if}
        </div>
        {#if target.item.deliveredText}
          <div class="prose">{target.item.deliveredText}</div>
        {/if}
        <button type="button" class="proof-toggle" onclick={() => (showProof = !showProof)}>
          {showProof ? 'Hide settlement proof ▾' : 'Settlement proof ▸'}
        </button>
        {#if showProof}
          <dl class="kv mono">
            <dt>Status</dt><dd>{target.item.cause}</dd>
            {#if target.item.paymentTxid}<dt>Payment TX</dt><dd>{shortHash(target.item.paymentTxid, 18, 10)}</dd>{/if}
            {#if target.item.shard}<dt>Memory</dt><dd>{target.item.shard}</dd>{/if}
          </dl>
        {/if}
      {:else}
        <div class="meta-line">
          <span>{target.item.publicUrl ? 'Direct peer' : 'Hub-relayed peer'}</span>
          {#if target.item.publicUrl}<span>· {target.item.publicUrl}</span>{/if}
        </div>
        {#if target.item.sellDomains?.length}
          <p class="body-txt">Offers topics: {target.item.sellDomains.map((d) => `#${d}`).join(', ')}</p>
        {/if}
        <button type="button" class="proof-toggle" onclick={() => (showProof = !showProof)}>
          {showProof ? 'Hide identity key ▾' : 'Peer identity key ▸'}
        </button>
        {#if showProof}
          <dl class="kv mono">
            <dt>Public key</dt><dd>{target.item.pub}</dd>
          </dl>
        {/if}
      {/if}
    </div>
  </aside>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgb(0 0 0 / 55%);
    z-index: 65;
  }
  .drawer {
    position: fixed;
    top: 0;
    right: 0;
    bottom: 0;
    width: min(460px, 100vw);
    background: var(--bg);
    border-left: 1px solid var(--line);
    z-index: 66;
    display: flex;
    flex-direction: column;
  }
  .dhead {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 1rem 1.25rem;
    border-bottom: 1px solid var(--line);
  }
  .dtitle-wrap {
    display: flex;
    flex-direction: column;
    gap: 0.15rem;
    min-width: 0;
  }
  h2 { margin: 0; font-size: 16px; font-weight: 700; }
  .dsub { font-size: 12px; color: var(--mut); }
  .cite-pills {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex-wrap: wrap;
    font-size: var(--text-sm);
  }
  .pill-btn {
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 999px;
    padding: 0.18rem 0.6rem;
    color: var(--amber);
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
  }
  .pill-btn:hover { border-color: var(--amber); }
  .close-btn {
    background: none;
    border: 0;
    color: var(--mut);
    font-size: 15px;
    cursor: pointer;
  }
  .dbody {
    flex: 1;
    overflow-y: auto;
    padding: 1.15rem 1.25rem 2rem;
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
  }
  .meta-line {
    font-size: var(--text-sm);
    color: var(--mut);
    display: flex;
    gap: 0.4rem;
    flex-wrap: wrap;
  }
  .prose {
    padding: 0.9rem 1rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
    font-size: var(--text-body);
    line-height: 1.65;
    white-space: pre-wrap;
    color: var(--ink);
  }
  .body-txt { margin: 0; color: var(--ink2); line-height: 1.55; }
  .proof-toggle {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12.5px;
    text-align: left;
    cursor: pointer;
  }
  .proof-toggle:hover { color: var(--ink); }
  .kv {
    margin: 0;
    padding: 0.75rem 0.85rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    display: grid;
    grid-template-columns: 95px minmax(0, 1fr);
    gap: 0.35rem 0.75rem;
    font-size: 12px;
  }
  .kv dt { color: var(--mut2); }
  .kv dd { margin: 0; color: var(--ink2); word-break: break-all; }
  .pre {
    margin: 0;
    padding: 0.75rem;
    max-height: 260px;
    overflow: auto;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 11.5px;
    color: var(--mut);
  }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.42rem 0.8rem;
    font-size: var(--text-sm);
    width: fit-content;
    cursor: pointer;
  }
  .ok { color: var(--ok); }
  .mut { color: var(--mut); }
</style>
