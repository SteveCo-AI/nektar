<script lang="ts">
  import { postJSON } from '../lib/api'
  import type { RepoSummary } from '../lib/types'

  interface CommandItem {
    id: string
    label: string
    hint: string
    run: () => void
  }

  interface RecallHit {
    shard: string
    seq: number
    text: string
    settled?: boolean
    anchorTxid?: string
  }

  interface GroundedResult {
    answer: string
    ungrounded: boolean
    receiptToken?: string
    verifyUrl?: string
    footer?: string
    anchorTxid?: string
  }

  interface Props {
    open: boolean
    initialMode?: 'cmd' | 'ask'
    commands: CommandItem[]
    repos?: RepoSummary[]
    onClose: () => void
    onOpenRepo?: (repo: string) => void
    onToast?: (msg: string, isErr?: boolean) => void
  }

  let { open, initialMode = 'cmd', commands, repos = [], onClose, onOpenRepo, onToast }: Props = $props()
  let q = $state('')
  let mode = $state<'cmd' | 'ask'>('cmd')
  let scopeRepo = $state('')
  let atRef = $state('')
  let compareHead = $state(false)
  let asking = $state(false)
  let askErr = $state('')
  let hits = $state<RecallHit[]>([])
  let headHits = $state<RecallHit[]>([])
  let grounded = $state<GroundedResult | null>(null)
  let inputEl = $state<HTMLInputElement | null>(null)

  const selectedRepoObj = $derived(repos.find((r) => r.repo === scopeRepo) ?? null)

  const refOptions = $derived.by(() => {
    const out: string[] = []
    const r = selectedRepoObj
    if (!r) return out
    for (const t of r.tags ?? []) {
      if (t.tag && !out.includes(t.tag)) out.push(t.tag)
    }
    for (const a of r.anchors ?? []) {
      const tag = `anchor/${a.n}`
      if (!out.includes(tag)) out.push(tag)
    }
    for (const b of r.branches ?? []) {
      if (b && b !== r.branch && !out.includes(b)) out.push(b)
    }
    return out
  })

  const filtered = $derived.by(() => {
    const t = q.trim().toLowerCase()
    if (!t) return commands
    return commands.filter((c) => `${c.label} ${c.hint}`.toLowerCase().includes(t))
  })

  $effect(() => {
    if (open) {
      q = ''
      mode = initialMode
      askErr = ''
      hits = []
      headHits = []
      grounded = null
      setTimeout(() => inputEl?.focus(), 10)
    }
  })

  function parseInlineScope(raw: string): { cleanQuery: string; shard: string; commit: string } {
    let text = raw.trim()
    let shard = scopeRepo
    let commit = atRef
    const m = text.match(/(?:^|\s)@([a-zA-Z0-9_.-]+:)?([a-zA-Z0-9_./-]+)\s*$/)
    if (m) {
      if (m[1]) shard = m[1].slice(0, -1)
      commit = m[2]
      text = text.slice(0, m.index).trim()
    }
    return { cleanQuery: text, shard, commit }
  }

  async function runAsk() {
    const { cleanQuery, shard, commit } = parseInlineScope(q)
    if (!cleanQuery) return
    mode = 'ask'
    asking = true
    askErr = ''
    hits = []
    headHits = []
    grounded = null
    try {
      const recallPayload: Record<string, unknown> = { query: cleanQuery, limit: 4 }
      if (shard) recallPayload.shard = shard
      if (commit) recallPayload.atCommit = commit
      const rRes = await postJSON<{ items?: RecallHit[]; results?: RecallHit[] }>('/v1/tools/recall', recallPayload)
      if (!rRes.ok) {
        askErr = rRes.data.error ?? `Recall failed (${rRes.status})`
        return
      }
      const list = (rRes.data.items ?? rRes.data.results ?? []).filter((x) => x && x.text)
      hits = list

      if (commit && compareHead) {
        const hPayload: Record<string, unknown> = { query: cleanQuery, limit: 4 }
        if (shard) hPayload.shard = shard
        const hRes = await postJSON<{ items?: RecallHit[]; results?: RecallHit[] }>('/v1/tools/recall', hPayload)
        if (hRes.ok) headHits = (hRes.data.items ?? hRes.data.results ?? []).filter((x) => x && x.text)
      }

      if (list.length === 0) {
        grounded = { answer: '', ungrounded: true }
        return
      }

      const claims = list.slice(0, 3).map((it) => ({
        text: it.text.trim(),
        cites: [{ shard: it.shard, seq: it.seq }]
      }))
      const gRes = await postJSON<GroundedResult>('/v1/tools/groundedAnswer', { claims, mode: 'remove' })
      if (gRes.ok) {
        grounded = gRes.data
      } else {
        grounded = { answer: list[0].text, ungrounded: true }
      }
    } catch (e) {
      askErr = e instanceof Error ? e.message : 'Recall request failed'
    } finally {
      asking = false
    }
  }

  function copyReceiptFooter() {
    if (!grounded?.receiptToken) return
    const vUrl = grounded.verifyUrl || `${window.location.origin}/v1/verify/${grounded.receiptToken}`
    const footer = grounded.footer?.trim() || `receipt: ${grounded.receiptToken}\nverify: ${vUrl}`
    void navigator.clipboard?.writeText(footer)
    onToast?.('Copied verifiable nektarr1.* receipt footer')
  }

  function pick(c: CommandItem) {
    onClose()
    c.run()
  }

  function onKey(e: KeyboardEvent) {
    if (!open) return
    if (e.key === 'Escape') {
      e.preventDefault()
      onClose()
    } else if (e.key === 'Tab') {
      e.preventDefault()
      mode = mode === 'cmd' ? 'ask' : 'cmd'
    } else if (e.key === 'Enter') {
      if (mode === 'ask' || (filtered.length === 0 && q.trim().length > 1)) {
        e.preventDefault()
        void runAsk()
      } else if (filtered.length > 0) {
        e.preventDefault()
        pick(filtered[0])
      }
    }
  }

  const headDrifted = $derived.by(() => {
    if (!atRef || !compareHead || headHits.length === 0) return false
    const a = hits.map((h) => `${h.shard}:${h.seq}:${h.text}`).join('|')
    const b = headHits.map((h) => `${h.shard}:${h.seq}:${h.text}`).join('|')
    return a !== b
  })
</script>

{#if open}
  <!-- svelte-ignore a11y_click_events_have_key_events -->
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="overlay" onclick={onClose}>
    <div class="palette" role="dialog" aria-modal="true" aria-label="Command Palette and Ask Brain" tabindex="-1" onclick={(e) => e.stopPropagation()} onkeydown={onKey}>
      <div class="ptop">
        <input
          bind:this={inputEl}
          bind:value={q}
          class="pin"
          placeholder={mode === 'ask'
            ? 'Ask your brain anything… (tip: append @anchor/1 to time-travel)'
            : 'Type a command, or press Tab to Ask & Time-Travel Brain…'}
        />
        <div class="pmode">
          <button type="button" class:on={mode === 'cmd'} onclick={() => (mode = 'cmd')}>Cmds</button>
          <button type="button" class:on={mode === 'ask'} onclick={() => (mode = 'ask')}>Ask Brain</button>
        </div>
      </div>

      {#if mode === 'ask'}
        <div class="scope-bar">
          <select
            class="scope-sel"
            bind:value={scopeRepo}
            onchange={() => {
              atRef = ''
            }}
            aria-label="Memory scope"
          >
            <option value="">All memories</option>
            {#each repos as r}
              <option value={r.repo}>#{r.repo}</option>
            {/each}
          </select>

          <select class="scope-sel" bind:value={atRef} aria-label="Time-travel commit or anchor">
            <option value="">@ HEAD (live)</option>
            {#each refOptions as ref}
              <option value={ref}>@ {ref}</option>
            {/each}
          </select>

          {#if atRef}
            <label class="cmp-toggle">
              <input type="checkbox" bind:checked={compareHead} onchange={() => q.trim() && void runAsk()} />
              <span>vs HEAD</span>
            </label>
          {/if}

          <button type="button" class="ask-go" disabled={asking || !q.trim()} onclick={() => void runAsk()}>
            {asking ? 'Proving…' : 'Recall ↵'}
          </button>
        </div>

        <div class="ask-body">
          {#if askErr}
            <div class="ask-err">{askErr}</div>
          {:else if asking}
            <div class="pempty">Searching BM25 + Mangle + verifying SPV leaf commitments…</div>
          {:else if grounded}
            {#if grounded.ungrounded || !grounded.receiptToken}
              <div class="ungrounded-box">
                <strong>Ungrounded</strong> — no verified memory fragment matched <code>{q.trim()}</code>{atRef ? ` at @${atRef}` : ''}.
                <div class="honesty">Honesty Rule: Nektar never emits a receipt footer when claims lack verified citations.</div>
              </div>
            {:else}
              <div class="ans-card">
                <div class="ans-head">
                  <span class="badge ok">Grounded · {hits.length} fragment{hits.length === 1 ? '' : 's'}</span>
                  {#if atRef}
                    <span class="badge time">@{atRef}</span>
                  {/if}
                  {#if grounded.anchorTxid}
                    <span class="badge spv">Anchored {grounded.anchorTxid.slice(0, 8)}…</span>
                  {/if}
                </div>
                <div class="ans-text">{grounded.answer}</div>
                <div class="cite-row">
                  {#each hits as h}
                    <button
                      type="button"
                      class="cite-pill"
                      onclick={() => {
                        if (onOpenRepo) {
                          onClose()
                          onOpenRepo(h.shard)
                        }
                      }}
                    >
                      #{h.shard}:{h.seq}
                    </button>
                  {/each}
                </div>

                {#if atRef && compareHead}
                  <div class="drift-box" class:changed={headDrifted}>
                    <div class="drift-hd">
                      <strong>@{atRef} vs HEAD</strong>
                      <span>{headDrifted ? 'Δ Drifted since snapshot' : '✓ Identical at HEAD'}</span>
                    </div>
                    {#if headDrifted && headHits[0]}
                      <div class="drift-body">HEAD now says (#{headHits[0].shard}:{headHits[0].seq}): {headHits[0].text.slice(0, 180)}</div>
                    {/if}
                  </div>
                {/if}

                <div class="rcp-bar">
                  <code class="rcp-tok">{grounded.receiptToken.slice(0, 28)}…</code>
                  <div class="rcp-acts">
                    <button type="button" class="rcp-btn" onclick={copyReceiptFooter}>Copy Receipt Footer</button>
                    {#if grounded.verifyUrl}
                      <a class="rcp-link" href={grounded.verifyUrl} target="_blank" rel="noreferrer">Verify ↗</a>
                    {/if}
                  </div>
                </div>
                <div class="honesty">Recorded + unaltered + derivable — never objective truth.</div>
              </div>
            {/if}
          {:else}
            <div class="pempty">Ask a question across your memories and press <code>Enter</code> for a receipt-backed answer.</div>
          {/if}
        </div>
      {:else}
        <div class="plist">
          {#if q.trim().length > 1}
            <button class="pitem ask-inline" onclick={() => void runAsk()}>
              <span>✦ Ask Brain: “{q.trim()}”</span>
              <small>Verified Recall + Receipt ↵</small>
            </button>
          {/if}
          {#each filtered as c}
            <button class="pitem" onclick={() => pick(c)}>
              <span>{c.label}</span>
              <small>{c.hint}</small>
            </button>
          {:else}
            {#if q.trim().length <= 1}
              <div class="pempty">No matching commands</div>
            {/if}
          {/each}
        </div>
      {/if}
    </div>
  </div>
{/if}

<style>
  .overlay {
    position: fixed; inset: 0; z-index: 80;
    background: rgb(0 0 0 / 62%); backdrop-filter: blur(4px);
    display: flex; align-items: flex-start; justify-content: center;
    padding: 10vh 1rem 1rem;
  }
  .palette {
    width: min(620px, 100%);
    background: var(--surf); border: 1px solid var(--line2); border-radius: var(--radius-lg);
    box-shadow: 0 24px 60px rgb(0 0 0 / 72%); overflow: hidden;
  }
  .ptop {
    display: flex; align-items: center; gap: 0.5rem;
    border-bottom: 1px solid var(--line); padding-right: 0.65rem;
  }
  .pin {
    flex: 1; min-width: 0; background: transparent; border: 0;
    color: var(--ink); padding: 0.9rem 1.05rem; font: inherit; font-size: 0.93rem; outline: none;
  }
  .pmode {
    display: inline-flex; background: var(--bg); border: 1px solid var(--line);
    border-radius: 8px; padding: 2px; gap: 2px; flex-shrink: 0;
  }
  .pmode button {
    background: transparent; border: 0; color: var(--mut); font: inherit;
    font-size: 12px; font-weight: 500; padding: 0.28rem 0.55rem; border-radius: 6px; cursor: pointer;
  }
  .pmode button.on { background: var(--surf2); color: var(--amber); font-weight: 600; }
  .scope-bar {
    display: flex; align-items: center; flex-wrap: wrap; gap: 0.45rem;
    padding: 0.5rem 0.85rem; background: var(--bg); border-bottom: 1px solid var(--line);
  }
  .scope-sel {
    background: var(--surf); border: 1px solid var(--line2); color: var(--ink);
    border-radius: 7px; padding: 0.28rem 0.5rem; font: inherit; font-size: 12px;
  }
  .cmp-toggle {
    display: inline-flex; align-items: center; gap: 0.3rem;
    font-size: 12px; color: var(--mut); cursor: pointer;
  }
  .ask-go {
    margin-left: auto; background: var(--amber); color: #09090b; border: 0;
    border-radius: 7px; padding: 0.3rem 0.7rem; font: inherit; font-size: 12.5px; font-weight: 600; cursor: pointer;
  }
  .ask-go:disabled { opacity: 0.45; cursor: default; }
  .ask-body { max-height: 390px; overflow-y: auto; padding: 0.75rem 0.9rem; }
  .ask-err { color: var(--bad); font-size: var(--text-sm); padding: 0.5rem; }
  .ungrounded-box {
    border: 1px solid var(--amber-line); background: var(--amber-soft); border-radius: 10px;
    padding: 0.75rem 0.85rem; font-size: var(--text-sm); color: var(--ink);
  }
  .ans-card {
    border: 1px solid var(--line); background: var(--bg); border-radius: 10px;
    padding: 0.75rem 0.85rem; display: grid; gap: 0.55rem;
  }
  .ans-head { display: flex; flex-wrap: wrap; gap: 0.4rem; align-items: center; }
  .badge {
    font-size: 11.5px; font-weight: 600; padding: 2px 8px;
    border-radius: 999px;
  }
  .badge.ok { background: var(--ok-soft); color: var(--ok); border: 1px solid var(--ok-line); }
  .badge.time { background: var(--amber-soft); color: var(--amber); border: 1px solid var(--amber-line); }
  .badge.spv { background: var(--surf); color: var(--ink2); border: 1px solid var(--line2); font-family: 'JetBrains Mono', ui-monospace, monospace; }
  .ans-text {
    font-size: var(--text-body); line-height: 1.55; color: var(--ink); white-space: pre-wrap;
    max-height: 190px; overflow-y: auto; padding-right: 0.25rem;
  }
  .cite-row { display: flex; flex-wrap: wrap; gap: 0.35rem; }
  .cite-pill {
    background: var(--surf); border: 1px solid var(--amber-line); color: var(--amber);
    border-radius: 6px; padding: 0.18rem 0.48rem; font: 600 12px 'JetBrains Mono', ui-monospace, monospace; cursor: pointer;
  }
  .cite-pill:hover { border-color: var(--amber); }
  .drift-box {
    border: 1px solid var(--line2); background: var(--surf); border-radius: 8px; padding: 0.5rem 0.65rem; font-size: 12.5px;
  }
  .drift-box.changed { border-color: var(--amber-line); background: var(--amber-soft); }
  .drift-hd { display: flex; justify-content: space-between; gap: 0.5rem; color: var(--ink); }
  .drift-body { margin-top: 0.3rem; color: var(--mut); line-height: 1.4; }
  .rcp-bar {
    display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;
    padding-top: 0.45rem; border-top: 1px solid var(--line);
  }
  .rcp-tok { font-family: 'JetBrains Mono', ui-monospace, monospace; font-size: 12px; color: var(--ok); }
  .rcp-acts { display: flex; align-items: center; gap: 0.45rem; }
  .rcp-btn {
    background: var(--surf); border: 1px solid var(--line2); color: var(--ink);
    border-radius: 6px; padding: 0.24rem 0.55rem; font: inherit; font-size: 12px; font-weight: 500; cursor: pointer;
  }
  .rcp-btn:hover { border-color: var(--amber); color: var(--amber); }
  .rcp-link { font-size: 12px; color: var(--amber); text-decoration: none; font-weight: 600; }
  .honesty { font-size: 11.5px; color: var(--mut2); }
  .plist { max-height: 320px; overflow-y: auto; padding: 0.4rem; display: grid; gap: 0.15rem; }
  .pitem {
    display: flex; align-items: center; justify-content: space-between; gap: 1rem;
    background: none; border: 0; color: var(--ink); font: inherit; font-size: 0.86rem;
    padding: 0.6rem 0.75rem; border-radius: 9px; cursor: pointer; text-align: left;
  }
  .pitem:hover { background: var(--hover); }
  .pitem.ask-inline { border: 1px dashed rgba(247, 153, 27, 0.38); background: rgba(247, 153, 27, 0.06); }
  .pitem.ask-inline span { color: #f7991b; font-weight: 600; }
  .pitem small { color: var(--mut); font-size: 0.76rem; }
  .pempty { padding: 1.2rem; text-align: center; color: var(--mut); font-size: 0.82rem; }
  .pempty code { color: #f7991b; font-family: ui-monospace, monospace; }
</style>
