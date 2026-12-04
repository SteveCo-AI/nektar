<script lang="ts">
  import type {
    FeedFragment,
    PulseSignal,
    Receipt,
    RepoSummary,
    State,
    VerifyReceiptPayload
  } from '../lib/types'
  import { postJSON } from '../lib/api'
  import { agoUnix, firstLine, fmtSats, prettyMemoryName } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'
  import MemoryDrawer from './MemoryDrawer.svelte'

  interface Props {
    s: State
    pulse: PulseSignal | null
    dockedCount: number
    detectedUndocked: number
    faucetBusy: boolean
    initialVerifyToken?: string
    openRepoRequest?: { repo: string; seq: number } | null
    onClearVerifyToken: () => void
    onOpenDock: () => void
    onOpenIngest: () => void
    onOpenCapsulePicker: () => void
    onRequestFaucet: () => void
    onSellMemory: (repo: string) => void
    onInspectMemory: (m: FeedFragment) => void
    onInspectReceipt: (r: Receipt) => void
    onForgetMemory: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    pulse,
    dockedCount,
    detectedUndocked,
    faucetBusy,
    initialVerifyToken = '',
    openRepoRequest = null,
    onClearVerifyToken,
    onOpenDock,
    onOpenIngest,
    onOpenCapsulePicker,
    onRequestFaucet,
    onSellMemory,
    onInspectMemory,
    onInspectReceipt,
    onForgetMemory,
    onRefresh,
    onToast
  }: Props = $props()

  let barMode = $state<'ask' | 'save' | 'verify'>('ask')
  let listTab = $state<'memories' | 'receipts'>('memories')
  let filterText = $state('')

  // Ask state
  let askQuery = $state('')
  let askScope = $state('')
  let busy = $state(false)
  let verifyResult = $state<{ data: VerifyReceiptPayload; token: string; url: string } | null>(null)
  let barError = $state('')

  // Save state
  let saveText = $state('')
  let saveMemory = $state('notes')

  // Verify token input
  let verifyInput = $state('')

  // Memory drawer state
  let inspectRepo = $state<string | null>(null)
  let lastOpenRepoSeq = 0

  $effect(() => {
    if (openRepoRequest && openRepoRequest.seq !== lastOpenRepoSeq) {
      lastOpenRepoSeq = openRepoRequest.seq
      inspectRepo = openRepoRequest.repo
    }
  })

  $effect(() => {
    if (initialVerifyToken) {
      barMode = 'verify'
      verifyInput = initialVerifyToken
      onClearVerifyToken()
      void runVerify(initialVerifyToken)
    }
  })

  // Merge repos + feed shards into one complete list of Memories (zero truncation!)
  type MemoryItem = {
    id: string
    name: string
    preview: string
    count: number
    anchored: boolean
    updatedAt: number
    priceSats?: number
    hasRepo: boolean
    latestFrag?: FeedFragment
  }

  const memories = $derived.by<MemoryItem[]>(() => {
    const map = new Map<string, MemoryItem>()
    const priceByShard = new Map<string, number>()
    for (const m of s.market ?? []) {
      if (m.active && (m.priceSats ?? 0) > 0) priceByShard.set(m.shard, m.priceSats ?? 0)
    }

    function isInternalCommitMsg(msg: string): boolean {
      const m = msg.trim().toLowerCase()
      return !m || m.startsWith('lattice: encrypted commit') || m.startsWith('auto-commit')
    }

    for (const r of s.repos ?? []) {
      map.set(r.repo, {
        id: r.repo,
        name: prettyMemoryName(r.repo),
        preview: firstLine(r.latestMessage || '', 130),
        count: Math.max(r.fragmentCount || 0, r.fileCount || 0, r.commitCount || 0),
        anchored: (r.anchorCount || 0) > 0,
        updatedAt: r.updatedAt || 0,
        priceSats: priceByShard.get(r.repo),
        hasRepo: true
      })
    }

    for (const f of s.feed ?? []) {
      const existing = map.get(f.shard)
      const fragPreview = firstLine(f.text, 130)
      if (!existing) {
        map.set(f.shard, {
          id: f.shard,
          name: prettyMemoryName(f.shard),
          preview: fragPreview,
          count: 1,
          anchored: Boolean(f.anchorTxid || f.settled),
          updatedAt: f.createdAt || 0,
          priceSats: priceByShard.get(f.shard),
          hasRepo: false,
          latestFrag: f
        })
      } else {
        const prevFragPreview = existing.latestFrag ? firstLine(existing.latestFrag.text, 130) : ''
        const isNewer = !existing.latestFrag || f.seq > existing.latestFrag.seq
        if (isNewer) {
          existing.latestFrag = f
          if (fragPreview && (isInternalCommitMsg(existing.preview) || existing.preview === prevFragPreview)) {
            existing.preview = fragPreview
          }
        }
        if (fragPreview && isInternalCommitMsg(existing.preview)) existing.preview = fragPreview
        if (f.anchorTxid || f.settled) existing.anchored = true
        if ((f.createdAt || 0) > existing.updatedAt) existing.updatedAt = f.createdAt || 0
      }
    }

    const q = filterText.trim().toLowerCase()
    return Array.from(map.values())
      .filter((m) => !q || `${m.id} ${m.name} ${m.preview}`.toLowerCase().includes(q))
      .sort((a, b) => b.updatedAt - a.updatedAt)
  })

  const receipts = $derived.by(() => {
    const q = filterText.trim().toLowerCase()
    return (s.receipts?.list ?? []).filter(
      (r) => !q || `${r.answer ?? ''} ${r.shards.join(' ')} ${r.token ?? ''}`.toLowerCase().includes(q)
    )
  })

  const showSetupHint = $derived(
    (dockedCount === 0 && detectedUndocked > 0) || (!s.treasury.funded && s.network === 'testnet')
  )

  async function runAsk(e?: Event) {
    e?.preventDefault()
    const q = askQuery.trim()
    if (!q || busy) return
    if (q.startsWith('nektarr1.') || q.startsWith('nektarx1.')) {
      barMode = 'verify'
      verifyInput = q
      await runVerify(q)
      return
    }
    busy = true
    barError = ''
    verifyResult = null
    try {
      const recPayload: Record<string, unknown> = { query: q, limit: 4 }
      if (askScope) recPayload.shard = askScope
      const rec = await postJSON<{
        items?: Array<{ shard: string; seq: number; text?: string }>
        results?: Array<{ shard: string; seq: number; text?: string }>
      }>('/v1/tools/recall', recPayload)
      if (!rec.ok) {
        barError = rec.data.error ?? `Recall failed (${rec.status})`
        return
      }
      const hits = (rec.data.items ?? rec.data.results ?? []).filter((h) => h && h.text)
      if (!hits.length) {
        barError = 'No matching facts found in your Memories yet. Save a note or buy a Capsule in Market.'
        return
      }
      const claims = hits.slice(0, 2).map((h) => {
        const snippet = firstLine(h.text, 220)
        return {
          text: snippet,
          cites: [{ shard: h.shard, seq: h.seq }],
          quotes: [{ quote: snippet, shard: h.shard, seq: h.seq }]
        }
      })
      const ga = await postJSON<{
        receiptToken?: string
        verifyUrl?: string
        answer?: string
        ungrounded?: boolean
      }>('/v1/tools/groundedAnswer', { claims })
      if (!ga.ok) {
        barError = ga.data.error ?? `Grounding failed (${ga.status})`
        return
      }
      const tok = ga.data.receiptToken ?? ''
      if (!tok) {
        barError = 'Answer could not be cryptographically grounded to your Memories.'
        return
      }
      await runVerify(tok, ga.data.verifyUrl ?? '')
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function runVerify(rawToken?: string, knownUrl = '') {
    const tok = (rawToken ?? verifyInput).trim().replace(/^#/, '')
    if (!tok) return
    busy = true
    barError = ''
    try {
      const r = await fetch('/v1/verify', {
        method: 'POST',
        headers: { 'content-type': 'application/json', accept: 'application/json' },
        body: JSON.stringify({ token: tok })
      })
      const data = (await r.json().catch(() => ({}))) as VerifyReceiptPayload & { error?: string }
      if (!r.ok && data.error) {
        barError = data.error
        return
      }
      verifyResult = { data, token: tok, url: knownUrl || data.receipt?.verifyUrl || `/v1/verify/${encodeURIComponent(tok)}` }
    } catch (e) {
      barError = String(e)
    } finally {
      busy = false
    }
  }

  async function runSave(e?: Event) {
    e?.preventDefault()
    const text = saveText.trim()
    const mem = saveMemory.trim().toLowerCase().replace(/[^a-z0-9._/-]+/g, '-') || 'notes'
    if (!text || busy) return
    busy = true
    barError = ''
    try {
      const r = await postJSON('/v1/tools/remember', {
        shard: mem,
        text,
        autoAnchor: s.treasury.funded
      })
      if (!r.ok) {
        barError = r.data.error ?? `Could not save note (${r.status})`
        return
      }
      saveText = ''
      onToast(s.treasury.funded ? `Saved & anchored to ${mem}` : `Saved locally to ${mem}`)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  function openMemoryItem(m: MemoryItem) {
    if (m.hasRepo) {
      inspectRepo = m.id
    } else if (m.latestFrag) {
      onInspectMemory(m.latestFrag)
    }
  }
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>Memories</h1>
      <p class="sub">One provable brain shared across your AI tools. Every factual answer carries a verifiable Receipt.</p>
    </div>
    <div class="head-acts">
      <button type="button" class="btn-sec" onclick={onOpenIngest}>Import files</button>
      <button type="button" class="btn-sec" onclick={onOpenCapsulePicker}>Open .nkt</button>
    </div>
  </header>

  {#if showSetupHint}
    <div class="setup-bar">
      <span class="setup-txt">
        {#if dockedCount === 0 && detectedUndocked > 0}
          Found {detectedUndocked} AI {detectedUndocked === 1 ? 'app' : 'apps'} ready to share these Memories.
        {:else}
          Claim free Testnet sats to anchor Memories and trade Capsules automatically.
        {/if}
      </span>
      <div class="setup-acts">
        {#if dockedCount === 0 && detectedUndocked > 0}
          <button type="button" class="btn-pri sm" onclick={onOpenDock}>Connect AI</button>
        {/if}
        {#if !s.treasury.funded && s.network === 'testnet'}
          <button type="button" class="btn-sec sm" disabled={faucetBusy} onclick={onRequestFaucet}>
            {faucetBusy ? 'Claiming…' : 'Get free test sats'}
          </button>
        {/if}
      </div>
    </div>
  {/if}

  <!-- Unified Ask / Save / Verify Workspace -->
  <section class="workspace" aria-label="Ask, save, or verify">
    <div class="seg-row">
      <div class="seg" role="tablist">
        <button type="button" role="tab" aria-selected={barMode === 'ask'} class:on={barMode === 'ask'} onclick={() => { barMode = 'ask'; barError = '' }}>
          Ask memories
        </button>
        <button type="button" role="tab" aria-selected={barMode === 'save'} class:on={barMode === 'save'} onclick={() => { barMode = 'save'; barError = '' }}>
          Save note
        </button>
        <button type="button" role="tab" aria-selected={barMode === 'verify'} class:on={barMode === 'verify'} onclick={() => { barMode = 'verify'; barError = '' }}>
          Verify receipt
        </button>
      </div>

      {#if barMode === 'ask' && memories.length > 0}
        <select class="scope-sel" bind:value={askScope} aria-label="Filter memory scope">
          <option value="">All memories</option>
          {#each memories as m}
            <option value={m.id}>{m.name}</option>
          {/each}
        </select>
      {/if}
    </div>

    {#if barMode === 'ask'}
      <form class="ask-form" onsubmit={runAsk}>
        <input
          type="text"
          class="main-in"
          bind:value={askQuery}
          placeholder="Ask your Memories, or paste a receipt token…"
          disabled={busy}
        />
        <button type="submit" class="btn-pri" disabled={busy || !askQuery.trim()}>
          {busy ? 'Verifying…' : 'Ask'}
        </button>
      </form>
    {:else if barMode === 'save'}
      <form class="save-form" onsubmit={runSave}>
        <textarea
          class="save-ta"
          rows="3"
          bind:value={saveText}
          placeholder="Write a fact, decision, or runbook note for all your AI tools to share…"
          disabled={busy}
        ></textarea>
        <div class="save-foot">
          <label class="mem-field">
            <span>Memory</span>
            <input type="text" bind:value={saveMemory} placeholder="notes" disabled={busy} />
          </label>
          <button type="submit" class="btn-pri" disabled={busy || !saveText.trim()}>
            {busy ? 'Saving…' : s.treasury.funded ? 'Save & anchor' : 'Save locally'}
          </button>
        </div>
      </form>
    {:else}
      <form class="ask-form" onsubmit={(e) => { e.preventDefault(); void runVerify() }}>
        <input
          type="text"
          class="main-in mono"
          bind:value={verifyInput}
          placeholder="Paste a nektarr1.* Memory Receipt or nektarx1.* Box Receipt token"
          disabled={busy}
        />
        <button type="submit" class="btn-pri" disabled={busy || !verifyInput.trim()}>
          {busy ? 'Checking…' : 'Verify'}
        </button>
      </form>
    {/if}

    {#if barError}
      <p class="bar-err">{barError}</p>
    {/if}

    {#if verifyResult}
      <div class="result-wrap">
        <ReceiptXRay
          data={verifyResult.data}
          token={verifyResult.token}
          verifyUrl={verifyResult.url}
          {onToast}
        />
      </div>
    {/if}
  </section>

  <!-- Memories / Receipts List -->
  <section class="list-sec">
    <div class="list-head">
      <div class="tabs" role="tablist">
        <button type="button" role="tab" aria-selected={listTab === 'memories'} class:on={listTab === 'memories'} onclick={() => (listTab = 'memories')}>
          Memories <span class="cnt num">{memories.length}</span>
        </button>
        <button type="button" role="tab" aria-selected={listTab === 'receipts'} class:on={listTab === 'receipts'} onclick={() => (listTab = 'receipts')}>
          Receipts <span class="cnt num">{receipts.length}</span>
        </button>
      </div>
      <input
        type="search"
        class="filter-in"
        bind:value={filterText}
        placeholder={listTab === 'memories' ? 'Filter memories…' : 'Filter receipts…'}
      />
    </div>

    {#if listTab === 'memories'}
      {#if memories.length === 0}
        <div class="empty">
          <p>No Memories yet.</p>
          <span>Save a note above, drop Markdown or code files anywhere on this window, or connect an AI app.</span>
        </div>
      {:else}
        <div class="rows">
          {#each memories as m (m.id)}
            <div class="row-item">
              <button type="button" class="row-main" onclick={() => openMemoryItem(m)}>
                <div class="row-top">
                  <span class="row-title">{m.name}</span>
                  <span class="row-meta">
                    <span class="num">{m.count} {m.count === 1 ? 'entry' : 'entries'}</span>
                    <span>·</span>
                    <span class:ok={m.anchored}>{m.anchored ? 'Anchored ✓' : 'Local'}</span>
                    {#if m.priceSats}
                      <span>·</span>
                      <span class="amber num">{fmtSats(m.priceSats)} sats</span>
                    {/if}
                    {#if m.updatedAt}
                      <span>·</span>
                      <span>{agoUnix(m.updatedAt)}</span>
                    {/if}
                  </span>
                </div>
                {#if m.preview}
                  <p class="row-preview">{m.preview}</p>
                {/if}
              </button>
              <div class="row-acts">
                <button type="button" class="row-btn" onclick={() => onSellMemory(m.id)}>Sell</button>
                {#if m.latestFrag && !m.hasRepo}
                  <button type="button" class="row-btn danger" onclick={() => onForgetMemory(m.latestFrag!.shard, m.latestFrag!.seq)}>Forget</button>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    {:else}
      {#if receipts.length === 0}
        <div class="empty">
          <p>No Receipts issued yet.</p>
          <span>Ask a question above or ask any connected AI app to recall a Memory.</span>
        </div>
      {:else}
        <div class="rows">
          {#each receipts as r (r.url || `${r.seq}-${r.at}`)}
            <button type="button" class="row-item clickable" onclick={() => onInspectReceipt(r)}>
              <div class="row-main">
                <div class="row-top">
                  <span class="row-title">
                    <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                    {firstLine(r.answer || `Verified answer (${r.shards.map(prettyMemoryName).join(', ')})`, 110)}
                  </span>
                  <span class="row-meta">
                    {#if r.sats && r.sats > 0}<span class="ok num">+{fmtSats(r.sats)} sats</span> · {/if}
                    <span>{r.anchored ? 'Anchored ✓' : 'Recorded'}</span>
                    {#if r.at}<span>· {agoUnix(Math.floor(r.at / 1000))}</span>{/if}
                  </span>
                </div>
              </div>
            </button>
          {/each}
        </div>
      {/if}
    {/if}
  </section>
</div>

<MemoryDrawer
  repo={inspectRepo}
  {pulse}
  onClose={() => (inspectRepo = null)}
  onSell={(r) => {
    inspectRepo = null
    onSellMemory(r)
  }}
  {onToast}
  {onRefresh}
/>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 960px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.5rem;
  }
  .head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
    flex-wrap: wrap;
  }
  h1 {
    margin: 0;
    font-size: var(--text-heading);
    font-weight: 700;
    letter-spacing: -0.025em;
  }
  .sub {
    margin: 0.25rem 0 0;
    color: var(--mut);
    font-size: var(--text-body);
    max-width: 60ch;
  }
  .head-acts {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }
  .setup-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.85rem;
    flex-wrap: wrap;
    padding: 0.7rem 1rem;
    background: var(--surf);
    border: 1px solid var(--amber-line);
    border-radius: var(--radius);
    font-size: var(--text-sm);
  }
  .setup-txt { color: var(--ink2); }
  .setup-acts { display: flex; gap: 0.5rem; }

  .workspace {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
    padding: 1rem 1.15rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
  }
  .seg-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .seg {
    display: inline-flex;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 2px;
    gap: 2px;
  }
  .seg button {
    background: none;
    border: 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    padding: 0.34rem 0.72rem;
    border-radius: 6px;
    cursor: pointer;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }
  .scope-sel {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink2);
    font-size: var(--text-sm);
    padding: 0.34rem 0.65rem;
  }
  .ask-form {
    display: flex;
    gap: 0.55rem;
  }
  .main-in {
    flex: 1;
    min-width: 0;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.62rem 0.85rem;
    font-size: var(--text-body);
  }
  .main-in:focus,
  .save-ta:focus,
  .mem-field input:focus,
  .filter-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .save-form {
    display: flex;
    flex-direction: column;
    gap: 0.6rem;
  }
  .save-ta {
    width: 100%;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.65rem 0.85rem;
    font-size: var(--text-body);
    resize: vertical;
  }
  .save-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .mem-field {
    display: inline-flex;
    align-items: center;
    gap: 0.5rem;
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .mem-field input {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.38rem 0.65rem;
    font-size: var(--text-sm);
    width: 170px;
  }
  .bar-err {
    margin: 0;
    color: var(--bad);
    font-size: var(--text-sm);
  }
  .result-wrap {
    margin-top: 0.25rem;
  }

  .btn-pri {
    background: var(--amber);
    color: #09090b;
    border: 0;
    border-radius: 8px;
    padding: 0.55rem 1.05rem;
    font-size: var(--text-body);
    font-weight: 600;
    cursor: pointer;
    flex-shrink: 0;
    transition: filter 140ms var(--ease);
  }
  .btn-pri:hover:not(:disabled) { filter: brightness(1.06); }
  .btn-pri:disabled { opacity: 0.45; cursor: default; }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.46rem 0.82rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .btn-sec:hover:not(:disabled) {
    border-color: var(--amber);
    color: var(--ink);
  }
  .sm { padding: 0.34rem 0.72rem; font-size: var(--text-sm); }

  .list-sec {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .list-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    border-bottom: 1px solid var(--line);
    padding-bottom: 0.6rem;
  }
  .tabs {
    display: flex;
    gap: 1.25rem;
  }
  .tabs button {
    background: none;
    border: 0;
    padding: 0.2rem 0;
    color: var(--mut);
    font-size: var(--text-body);
    font-weight: 500;
    cursor: pointer;
    display: inline-flex;
    align-items: center;
    gap: 0.4rem;
    border-bottom: 2px solid transparent;
    margin-bottom: -0.66rem;
    padding-bottom: 0.55rem;
  }
  .tabs button.on {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }
  .cnt {
    font-size: 12px;
    color: var(--mut2);
  }
  .filter-in {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.38rem 0.7rem;
    font-size: var(--text-sm);
    width: 220px;
  }
  .rows {
    display: flex;
    flex-direction: column;
  }
  .row-item {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.85rem 0.65rem;
    border-bottom: 1px solid var(--line);
    background: none;
    border-left: 0;
    border-right: 0;
    border-top: 0;
    width: 100%;
    text-align: left;
    transition: background-color 140ms var(--ease);
  }
  .row-item:hover { background: var(--surf); }
  .row-item.clickable { cursor: pointer; }
  .row-main {
    flex: 1;
    min-width: 0;
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    color: inherit;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
  }
  .row-top {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .row-title {
    font-weight: 600;
    color: var(--ink);
    display: inline-flex;
    align-items: center;
    gap: 0.45rem;
  }
  .row-meta {
    font-size: var(--text-sm);
    color: var(--mut2);
    display: inline-flex;
    align-items: center;
    gap: 0.38rem;
    flex-wrap: wrap;
  }
  .row-preview {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--mut);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .row-acts {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    flex-shrink: 0;
  }
  .row-btn {
    background: transparent;
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--mut);
    font-size: 12px;
    font-weight: 500;
    padding: 0.28rem 0.6rem;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .row-btn:hover { border-color: var(--amber); color: var(--ink); }
  .row-btn.danger:hover { border-color: var(--bad); color: var(--bad); }
  .rdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
  }
  .rdot.ok { background: var(--ok); }
  .rdot.bad { background: var(--bad); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .empty {
    padding: 2.5rem 1rem;
    text-align: center;
    color: var(--mut);
  }
  .empty p {
    margin: 0 0 0.3rem;
    color: var(--ink2);
    font-weight: 600;
  }
  .empty span { font-size: var(--text-sm); }

  @media (max-width: 720px) {
    .page { padding: 1rem 1rem 2rem; }
    .ask-form { flex-direction: column; }
    .filter-in { width: 100%; }
  }
</style>
