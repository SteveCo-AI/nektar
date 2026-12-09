<script lang="ts">
  import type {
    FeedFragment,
    MemoryDeepLink,
    Receipt,
    State,
    ThreadNode,
    VerifyReceiptPayload
  } from '../lib/types'
  import {
    connectionsForFact,
    receiptKey,
    type SealRecord
  } from '../lib/graph'
  import MemoryTree from './MemoryTree.svelte'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    s: State
    seals: SealRecord[]
    node: ThreadNode
    hydratedFact?: FeedFragment | null
    deepLink?: MemoryDeepLink | null
    canBack: boolean
    marketEnabled: boolean
    externalVerify: { data: VerifyReceiptPayload; token: string; url: string } | null
    proving: boolean
    anchoring: boolean
    onBack: () => void
    onNavigate: (next: ThreadNode) => void
    onOpenShelf: (shard: string) => void
    onOpenMemory: (shard: string, seq?: number, opts?: { receipt?: string; cite?: number }) => void
    onInspectReceipt: (token: string) => void
    onTestInPlayground: (shard: string) => void
    onDismissDeepLink?: () => void
    onProveFact: (f: FeedFragment) => Promise<void>
    onAnchorShard: (shard: string) => Promise<void>
    onForgetFact: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    seals,
    node,
    hydratedFact = null,
    deepLink = null,
    canBack,
    marketEnabled,
    externalVerify,
    proving,
    anchoring,
    onBack,
    onNavigate,
    onOpenShelf,
    onOpenMemory,
    onInspectReceipt,
    onTestInPlayground,
    onDismissDeepLink,
    onProveFact,
    onAnchorShard,
    onForgetFact,
    onRefresh,
    onToast
  }: Props = $props()

  let verifyPayload = $state<VerifyReceiptPayload | null>(null)
  let verifyLoading = $state(false)

  const activeFact = $derived.by(() => {
    if (node?.kind !== 'fact') return null
    const fromFeed = (s.feed ?? []).find((f) => f.shard === node.shard && f.seq === node.seq)
    if (fromFeed) return fromFeed
    if (hydratedFact && hydratedFact.shard === node.shard && hydratedFact.seq === node.seq) {
      return hydratedFact
    }
    return null
  })
  const activeReceipt = $derived(
    node?.kind === 'proof' ? (s.receipts?.list ?? []).find((r) => receiptKey(r) === node.key) ?? null : null
  )
  const factLinks = $derived(activeFact ? connectionsForFact(s, activeFact, seals) : null)

  $effect(() => {
    const n = node
    verifyPayload = null
    verifyLoading = false
    if (n?.kind === 'proof') {
      const tok = n.token || activeReceipt?.token
      const url = activeReceipt?.url || (tok ? `/v1/verify/${encodeURIComponent(tok)}` : '')
      if (url && !(externalVerify && (externalVerify.token === tok || n.key === '__external__'))) {
        verifyLoading = true
        void fetch(url, { headers: { accept: 'application/json' } })
          .then((r) => (r.ok ? r.json() : null))
          .then((j) => {
            if (j) verifyPayload = j as VerifyReceiptPayload
          })
          .finally(() => (verifyLoading = false))
      }
    }
  })

  function openProofFromTree(r: Receipt) {
    onNavigate({ kind: 'proof', key: receiptKey(r), token: r.token })
  }
</script>

<aside class="detail-pane" aria-label="Inspector">
  {#if canBack}
    <button type="button" class="back-btn" onclick={onBack}>← Back</button>
  {/if}

  {#if activeFact && factLinks}
    <MemoryTree
      {s}
      fact={activeFact}
      links={factLinks}
      deepLink={deepLink && deepLink.shard === activeFact.shard && (!deepLink.seq || deepLink.seq === activeFact.seq) ? deepLink : null}
      {marketEnabled}
      {proving}
      {anchoring}
      {onAnchorShard}
      {onProveFact}
      onOpenProof={openProofFromTree}
      {onOpenMemory}
      {onInspectReceipt}
      {onTestInPlayground}
      {onDismissDeepLink}
      {onOpenShelf}
      {onForgetFact}
      {onRefresh}
      {onToast}
    />
  {:else if node?.kind === 'proof'}
    {@const resolvedVerify = externalVerify && (node.key === '__external__' || externalVerify.token === node.token) ? externalVerify : verifyPayload ? { data: verifyPayload, token: node.token || activeReceipt?.token || '', url: activeReceipt?.url || '' } : null}
    <div class="sec-block">
      <div class="pane-lbl">Grounded proof</div>
      {#if verifyLoading}
        <p class="mut sm">Verifying proof…</p>
      {:else if resolvedVerify}
        <ReceiptXRay
          data={resolvedVerify.data}
          token={resolvedVerify.token}
          verifyUrl={resolvedVerify.url}
          borderless
          stampAnimate
          onOpenSource={(shard, seq) =>
            onOpenMemory(shard, seq, { receipt: resolvedVerify.token || undefined })
          }
          onOpenMemory={(shard, seq) => onOpenMemory(shard, seq)}
          {onRefresh}
          {onToast}
        />
      {:else if activeReceipt}
        <p class="prose">{activeReceipt.answer || 'Citation proof'}</p>
      {/if}
    </div>
  {:else}
    <div class="empty-pane">
      Select a memory on the left to inspect its revision tree, diffs, or proofs.
    </div>
  {/if}
</aside>

<style>
  .detail-pane {
    position: sticky;
    top: 72px;
    max-height: calc(100vh - 88px);
    overflow-y: auto;
    padding: 0.2rem 0.25rem 2rem 1.5rem;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
  }

  .back-btn {
    width: fit-content;
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }

  .sec-block {
    display: flex;
    flex-direction: column;
    gap: 0.7rem;
  }
  .pane-lbl {
    font-size: var(--text-sm);
    color: var(--mut);
    font-weight: 500;
  }
  .prose {
    margin: 0;
    font-size: var(--text-body);
    line-height: 1.6;
    color: var(--ink);
  }
  .empty-pane {
    padding: 2.5rem 0.5rem;
    color: var(--mut);
    font-size: var(--text-sm);
  }
  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
  }

  @media (max-width: 900px) {
    .detail-pane {
      position: static;
      max-height: none;
      padding: 1.25rem 0 0;
      border-top: 1px solid var(--line);
    }
  }
</style>
