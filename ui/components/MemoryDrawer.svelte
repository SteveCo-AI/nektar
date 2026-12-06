<script lang="ts">
  import type {
    PulseSignal,
    Receipt,
    RepoAnchorSummary,
    RepoBlob,
    RepoCommit,
    RepoTreeEntry,
    UnifiedFileDiff,
    VerifyReceiptPayload
  } from '../lib/types'
  import { operatorFetch, operatorJSON } from '../lib/api'
  import { agoMs, agoUnix, decodeInline, firstLine, fmtBytes, fmtSats, prettyMemoryName, shortHash, shortSha } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  export type MemoryDrawerTab = 'files' | 'history' | 'anchors' | 'receipts'

  interface Props {
    repo: string | null
    initialPath?: string | null
    initialTab?: MemoryDrawerTab
    openSeq?: number
    fallbackReceipts?: Receipt[]
    pulse: PulseSignal | null
    onClose: () => void
    onSell: (repo: string) => void
    onOpenSource?: (shard: string, path?: string) => void
    onToast: (msg: string, isErr?: boolean) => void
    onRefresh: () => Promise<void>
  }

  let {
    repo,
    initialPath = null,
    initialTab = 'files',
    openSeq = 0,
    fallbackReceipts = [],
    pulse,
    onClose,
    onSell,
    onOpenSource,
    onToast,
    onRefresh
  }: Props = $props()

  let tab = $state<MemoryDrawerTab>('files')
  let branch = $state('main')
  let branches = $state<string[]>([])
  let commits = $state<RepoCommit[]>([])
  let anchors = $state<RepoAnchorSummary[]>([])
  let repoReceipts = $state<Receipt[]>([])
  let entries = $state<RepoTreeEntry[]>([])
  let blobs = $state<Record<string, RepoBlob>>({})
  let loading = $state(false)
  let busy = $state(false)

  // File view / inline edit
  let selectedPath = $state<string | null>(null)
  let openedFromCitation = $state(false)
  let editContent = $state('')
  let editing = $state(false)
  let addingNote = $state(false)
  let newPath = $state('')
  let newText = $state('')

  // History diff
  let selectedCommit = $state<RepoCommit | null>(null)
  let diffs = $state<UnifiedFileDiff[]>([])
  let diffLoading = $state(false)

  // Inline Receipt X-Ray inside this Memory
  let expandedReceiptKey = $state<string | null>(null)
  let verifyCache = $state<Record<string, VerifyReceiptPayload>>({})
  let verifyLoadingKey = $state<string | null>(null)

  function receiptKey(r: Receipt): string {
    return r.token || r.url || `${r.seq}-${r.at ?? 0}`
  }

  const displayReceipts = $derived.by<Receipt[]>(() => {
    const seen = new Set<string>()
    const merged: Receipt[] = []
    for (const r of repoReceipts) {
      const k = receiptKey(r)
      if (!seen.has(k)) {
        seen.add(k)
        merged.push(r)
      }
    }
    if (repo) {
      for (const r of fallbackReceipts) {
        if (!r.shards.includes(repo)) continue
        const k = receiptKey(r)
        if (!seen.has(k)) {
          seen.add(k)
          merged.push(r)
        }
      }
    }
    return merged.sort((a, b) => (b.at ?? 0) - (a.at ?? 0))
  })

  function findMatchingPath(list: RepoTreeEntry[], wanted: string | null): string | null {
    if (!wanted) return null
    const clean = wanted.trim().replace(/^\/+/, '')
    if (!clean) return null
    const exact = list.find((e) => e.path === clean || e.path.replace(/^\/+/, '') === clean)
    return exact ? exact.path : null
  }

  async function loadRepo(target: string, br: string, wantedPath: string | null = null) {
    loading = true
    try {
      const r = await fetch(`/v1/repos/${encodeURIComponent(target)}?branch=${encodeURIComponent(br)}`)
      if (!r.ok) {
        onToast(`Could not load memory (${r.status})`, true)
        return
      }
      const data = (await r.json()) as {
        branch?: string
        branches?: string[]
        commits?: RepoCommit[]
        anchors?: RepoAnchorSummary[]
        receipts?: Receipt[]
        tree?: { entries?: RepoTreeEntry[] }
        blobs?: Record<string, RepoBlob>
      }
      branch = data.branch || br || 'main'
      branches = data.branches ?? [branch]
      commits = data.commits ?? []
      anchors = data.anchors ?? []
      repoReceipts = data.receipts ?? []

      if (data.tree?.entries) {
        entries = data.tree.entries
        blobs = data.blobs ?? {}
      } else {
        const head = commits[0]?.commitHash
        if (head) {
          const tr = await fetch(`/v1/repos/${encodeURIComponent(target)}/tree?commit=${encodeURIComponent(head)}`)
          if (tr.ok) {
            const td = (await tr.json()) as { tree?: { entries?: RepoTreeEntry[] }; blobs?: Record<string, RepoBlob> }
            entries = td.tree?.entries ?? []
            blobs = td.blobs ?? {}
          }
        } else {
          entries = []
          blobs = {}
        }
      }

      if (wantedPath) {
        const match = findMatchingPath(entries, wantedPath)
        if (match) {
          tab = 'files'
          selectedPath = match
          openedFromCitation = true
        }
      }
    } finally {
      loading = false
    }
  }

  async function toggleReceipt(r: Receipt) {
    const key = receiptKey(r)
    if (expandedReceiptKey === key) {
      expandedReceiptKey = null
      return
    }
    expandedReceiptKey = key
    if (verifyCache[key]) return
    const url = r.url || (r.token ? `/v1/verify/${encodeURIComponent(r.token)}` : '')
    if (!url) return
    verifyLoadingKey = key
    try {
      const res = await fetch(url, { headers: { accept: 'application/json' } })
      if (res.ok) {
        const j = (await res.json()) as VerifyReceiptPayload
        verifyCache = { ...verifyCache, [key]: j }
      }
    } finally {
      if (verifyLoadingKey === key) verifyLoadingKey = null
    }
  }

  function handleInlineSourceClick(shard: string, path?: string) {
    if (repo && shard === repo) {
      const match = findMatchingPath(entries, path ?? null)
      tab = 'files'
      editing = false
      selectedPath = match
      openedFromCitation = Boolean(match)
      return
    }
    onOpenSource?.(shard, path)
  }

  $effect(() => {
    void openSeq
    if (repo) {
      tab = initialPath ? 'files' : initialTab
      selectedPath = null
      openedFromCitation = false
      selectedCommit = null
      expandedReceiptKey = null
      editing = false
      addingNote = false
      void loadRepo(repo, 'main', initialPath)
    }
  })

  let lastPulseSeq = 0
  $effect(() => {
    if (!repo || !pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    if (
      pulse.event === 'remember' ||
      pulse.event === 'anchor' ||
      pulse.event === 'repo_merge' ||
      pulse.event === 'repo_import' ||
      pulse.event === 'receipt' ||
      pulse.event === 'grounded'
    ) {
      void loadRepo(repo, branch)
    }
  })

  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && repo) onClose()
  }

  const activeEntry = $derived(entries.find((e) => e.path === selectedPath) ?? null)
  const activeBlob = $derived(activeEntry ? blobs[activeEntry.blobHash] : null)
  const activeText = $derived(activeBlob ? decodeInline(activeBlob.inline) : '')

  async function inspectCommit(c: RepoCommit) {
    if (!repo) return
    selectedCommit = c
    diffLoading = true
    diffs = []
    try {
      const parent = c.parents?.[0]?.commitHash ?? ''
      const url = parent
        ? `/v1/repos/${encodeURIComponent(repo)}/diff?base=${encodeURIComponent(parent)}&head=${encodeURIComponent(c.commitHash)}`
        : `/v1/repos/${encodeURIComponent(repo)}/diff?head=${encodeURIComponent(c.commitHash)}`
      const r = await fetch(url)
      if (r.ok) {
        const j = (await r.json()) as { files?: UnifiedFileDiff[] }
        diffs = j.files ?? []
      }
    } finally {
      diffLoading = false
    }
  }

  async function saveEdit() {
    if (!repo || !selectedPath || busy) return
    busy = true
    try {
      const r = await fetch(`/v1/repos/${encodeURIComponent(repo)}/file`, {
        method: 'PUT',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ path: selectedPath, content: editContent, branch, message: `Update ${selectedPath}` })
      })
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Could not save changes', true)
        return
      }
      editing = false
      onToast(`Saved ${selectedPath}`)
      await loadRepo(repo, branch)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function addFile() {
    if (!repo || !newPath.trim() || !newText.trim() || busy) return
    busy = true
    try {
      const path = newPath.trim().replace(/^\/+/, '')
      const r = await fetch(`/v1/repos/${encodeURIComponent(repo)}/file`, {
        method: 'PUT',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ path, content: newText, branch, message: `Add ${path}` })
      })
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Could not add file', true)
        return
      }
      addingNote = false
      newPath = ''
      newText = ''
      onToast(`Added ${path}`)
      await loadRepo(repo, branch)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function revertTo(commitHash: string) {
    if (!repo || busy) return
    busy = true
    try {
      const r = await operatorJSON('POST', '/v1/tools/repo', { action: 'revert', repo, branch, commit: commitHash }, `Revert ${repo}`)
      if (!r) return
      if (!r.ok) onToast(r.data.error ?? 'Revert failed', true)
      else {
        onToast(`Reverted ${shortSha(commitHash)}`)
        await loadRepo(repo, branch)
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function anchorNow() {
    if (!repo || busy) return
    busy = true
    try {
      const r = await operatorJSON('POST', '/v1/tools/anchor', { shard: repo }, `Anchor ${repo}`)
      if (!r) return
      if (!r.ok) onToast(r.data.error ?? 'Anchor failed', true)
      else {
        onToast(`Anchored ${prettyMemoryName(repo)}`)
        await loadRepo(repo, branch)
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function exportCapsule() {
    if (!repo || busy) return
    busy = true
    try {
      const url = `/v1/repos/${encodeURIComponent(repo)}/capsule?branch=${encodeURIComponent(branch)}`
      const r = await operatorFetch('GET', url, undefined, `Export ${repo}.nkt Capsule`)
      if (!r || !r.ok) {
        onToast('Capsule export failed', true)
        return
      }
      const blob = await r.blob()
      const a = document.createElement('a')
      a.href = URL.createObjectURL(blob)
      a.download = `${repo}.nkt`
      a.click()
      URL.revokeObjectURL(a.href)
      onToast(`Exported ${repo}.nkt`)
    } finally {
      busy = false
    }
  }
</script>

<svelte:window onkeydown={onKey} />

{#if repo}
  <div class="backdrop" role="presentation" onclick={onClose}></div>
  <aside class="drawer" aria-label="Memory details">
    <header class="dhead">
      <div class="dtitle">
        <h2>{prettyMemoryName(repo)}</h2>
        {#if branches.length > 1}
          <select class="br-sel" value={branch} onchange={(e) => { const b = e.currentTarget.value; branch = b; void loadRepo(repo!, b) }}>
            {#each branches as b}<option value={b}>{b}</option>{/each}
          </select>
        {/if}
      </div>
      <div class="dacts">
        <button type="button" class="btn-sec sm" onclick={() => onSell(repo!)}>Sell</button>
        <button type="button" class="btn-sec sm" disabled={busy} onclick={exportCapsule}>Export .nkt</button>
        <button type="button" class="close-btn" onclick={onClose} aria-label="Close">✕</button>
      </div>
    </header>

    <div class="dtabs">
      <button type="button" class:on={tab === 'files'} onclick={() => { tab = 'files'; selectedPath = null; openedFromCitation = false }}>
        Files <span class="num">{entries.length}</span>
      </button>
      <button type="button" class:on={tab === 'history'} onclick={() => { tab = 'history'; selectedCommit = null }}>
        History <span class="num">{commits.length}</span>
      </button>
      <button type="button" class:on={tab === 'anchors'} onclick={() => (tab = 'anchors')}>
        Anchors <span class="num">{anchors.length}</span>
      </button>
      <button type="button" class:on={tab === 'receipts'} onclick={() => (tab = 'receipts')}>
        Receipts <span class="num">{displayReceipts.length}</span>
      </button>
    </div>

    <div class="dbody">
      {#if loading}
        <p class="mut">Loading memory…</p>
      {:else if tab === 'files'}
        {#if selectedPath && activeEntry}
          <div class="subhead">
            <button type="button" class="back-btn" onclick={() => { selectedPath = null; editing = false; openedFromCitation = false }}>← All files</button>
            <span class="mono path-lbl">{activeEntry.path}</span>
            {#if !editing}
              <button type="button" class="btn-sec sm" onclick={() => { editContent = activeText; editing = true }}>Edit</button>
            {/if}
          </div>
          {#if openedFromCitation}
            <div class="cite-banner">
              <span>Opened directly from a cited Receipt</span>
              <button type="button" class="cite-link" onclick={() => (tab = 'receipts')}>
                View all Receipts ({displayReceipts.length}) →
              </button>
            </div>
          {/if}
          {#if editing}
            <textarea class="editor mono" rows="14" bind:value={editContent}></textarea>
            <div class="ed-foot">
              <button type="button" class="btn-sec sm" onclick={() => (editing = false)}>Cancel</button>
              <button type="button" class="btn-pri sm" disabled={busy} onclick={saveEdit}>{busy ? 'Saving…' : 'Save revision'}</button>
            </div>
          {:else}
            <pre class="file-pre mono">{activeText || '(Binary or external content)'}</pre>
          {/if}
        {:else}
          <div class="subhead">
            <span class="mut">{entries.length} {entries.length === 1 ? 'file' : 'files'}</span>
            <button type="button" class="btn-sec sm" onclick={() => (addingNote = !addingNote)}>
              {addingNote ? 'Cancel' : '+ Add file'}
            </button>
          </div>
          {#if addingNote}
            <div class="add-box">
              <input type="text" class="in" bind:value={newPath} placeholder="notes/summary.md" />
              <textarea class="editor" rows="5" bind:value={newText} placeholder="Write content…"></textarea>
              <button type="button" class="btn-pri sm" disabled={busy || !newPath.trim() || !newText.trim()} onclick={addFile}>
                {busy ? 'Saving…' : 'Commit file'}
              </button>
            </div>
          {/if}
          {#if entries.length === 0}
            <p class="mut">No files stored in this Memory yet.</p>
          {:else}
            <div class="flist">
              {#each entries as e (e.path)}
                <button type="button" class="frow" onclick={() => { selectedPath = e.path; openedFromCitation = false }}>
                  <span class="mono">{e.path}</span>
                  <span class="mut num">{fmtBytes(e.size)}</span>
                </button>
              {/each}
            </div>
          {/if}
        {/if}
      {:else if tab === 'history'}
        {#if selectedCommit}
          <div class="subhead">
            <button type="button" class="back-btn" onclick={() => (selectedCommit = null)}>← All revisions</button>
            <span class="mono">{shortSha(selectedCommit.commitHash)}</span>
            <button type="button" class="btn-sec sm" disabled={busy} onclick={() => revertTo(selectedCommit!.commitHash)}>Revert</button>
          </div>
          <p class="cmsg">{selectedCommit.message || 'Memory update'}</p>
          {#if diffLoading}
            <p class="mut">Computing diff…</p>
          {:else if diffs.length === 0}
            <p class="mut">No textual diff for this revision.</p>
          {:else}
            {#each diffs as fd}
              <div class="diff-file">
                <div class="diff-hd mono">{fd.path} <span class="ok">+{fd.additions}</span> <span class="bad">-{fd.deletions}</span></div>
                {#if fd.lines?.length}
                  <pre class="diff-pre mono">{#each fd.lines as ln}<span class="dl" class:add={ln.op === '+'} class:del={ln.op === '-'}>{ln.op} {ln.text}
</span>{/each}</pre>
                {/if}
              </div>
            {/each}
          {/if}
        {:else if commits.length === 0}
          <p class="mut">No revisions recorded yet.</p>
        {:else}
          <div class="flist">
            {#each commits as c (c.commitHash)}
              <button type="button" class="frow col" onclick={() => void inspectCommit(c)}>
                <div class="crow-top">
                  <span class="c-title">{c.message || 'Memory revision'}</span>
                  <span class="mut">{agoUnix(c.timestamp)}</span>
                </div>
                <span class="mut mono sm-txt">{shortSha(c.commitHash)} {c.anchorTxid ? '· Anchored ✓' : ''}</span>
              </button>
            {/each}
          </div>
        {/if}
      {:else if tab === 'anchors'}
        <div class="subhead">
          <span class="mut">{anchors.length} BSV on-chain {anchors.length === 1 ? 'anchor' : 'anchors'}</span>
          <button type="button" class="btn-pri sm" disabled={busy} onclick={anchorNow}>
            {busy ? 'Anchoring…' : 'Anchor now'}
          </button>
        </div>
        <p class="tab-hint">BSV Anchors timestamp this Memory's Merkle root on-chain so nobody can silently alter its facts later.</p>
        {#if anchors.length === 0}
          <p class="mut">This Memory has not been anchored on-chain yet. Click "Anchor now" once your wallet is funded.</p>
        {:else}
          <div class="flist">
            {#each anchors as a (a.n)}
              <div class="prow">
                <div class="crow-top">
                  <span>Anchor #{a.n} · {a.size} {a.size === 1 ? 'entry' : 'entries'}</span>
                  <span class:ok={a.settled} class:amber={!a.settled}>{a.settled ? `Block ${a.blockHeight}` : 'Broadcast'}</span>
                </div>
                <span class="mut mono sm-txt">{shortHash(a.txid, 18, 10)}</span>
              </div>
            {/each}
          </div>
        {/if}
      {:else}
        <div class="subhead">
          <span class="mut">{displayReceipts.length} {displayReceipts.length === 1 ? 'Receipt' : 'Receipts'} citing this Memory</span>
        </div>
        <p class="tab-hint">Signed citation slips issued whenever an AI answer quoted facts from this Memory. Click any Receipt to inspect its X-Ray proof inline.</p>
        {#if displayReceipts.length === 0}
          <p class="mut">No AI answers have cited this Memory yet. Ask a question about it in Memories or from a docked AI app to generate a verifiable Receipt.</p>
        {:else}
          <div class="rlist">
            {#each displayReceipts as r (receiptKey(r))}
              {@const key = receiptKey(r)}
              {@const isOpen = expandedReceiptKey === key}
              {@const otherShards = r.shards.filter((sh) => sh !== repo)}
              <div class="rcp-item" class:open={isOpen}>
                <button type="button" class="rcp-head" onclick={() => void toggleReceipt(r)} aria-expanded={isOpen}>
                  <div class="rcp-top">
                    <span class="rcp-title">
                      <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                      <span>{firstLine(r.answer || `Verified answer citing ${prettyMemoryName(repo)}`, 110)}</span>
                    </span>
                    <span class="rcp-chev mut">{isOpen ? '▾' : '▸'}</span>
                  </div>
                  <div class="rcp-meta">
                    <span class:ok={r.verdict === 'green' || r.anchored}>{r.anchored ? 'Anchored ✓' : 'Local'}</span>
                    {#if otherShards.length > 0}
                      <span>· also cites {otherShards.map(prettyMemoryName).join(', ')}</span>
                    {/if}
                    {#if r.sats && r.sats > 0}
                      <span class="ok num">· +{fmtSats(r.sats)} sats</span>
                    {/if}
                    {#if r.at}
                      <span>· {agoMs(r.at)}</span>
                    {/if}
                  </div>
                </button>
                {#if isOpen}
                  <div class="rcp-body">
                    {#if verifyLoadingKey === key}
                      <p class="mut sm-txt">Loading Receipt X-Ray…</p>
                    {:else if verifyCache[key]}
                      <ReceiptXRay
                        data={verifyCache[key]}
                        token={r.token ?? ''}
                        verifyUrl={r.url ?? ''}
                        compact
                        onOpenSource={handleInlineSourceClick}
                        {onToast}
                      />
                    {:else}
                      <p class="mut sm-txt">Could not load full Receipt details.</p>
                    {/if}
                  </div>
                {/if}
              </div>
            {/each}
          </div>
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
    z-index: 60;
  }
  .drawer {
    position: fixed;
    top: 0;
    right: 0;
    bottom: 0;
    width: min(560px, 100vw);
    background: var(--bg);
    border-left: 1px solid var(--line);
    z-index: 61;
    display: flex;
    flex-direction: column;
  }
  .dhead {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 1rem 1.25rem;
    border-bottom: 1px solid var(--line);
  }
  .dtitle {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    min-width: 0;
  }
  h2 {
    margin: 0;
    font-size: 16px;
    font-weight: 700;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .br-sel {
    background: var(--surf);
    border: 1px solid var(--line);
    color: var(--ink2);
    border-radius: 6px;
    font-size: 12px;
    padding: 0.2rem 0.45rem;
  }
  .dacts {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-shrink: 0;
  }
  .close-btn {
    background: none;
    border: 0;
    color: var(--mut);
    font-size: 15px;
    padding: 0.25rem 0.4rem;
    cursor: pointer;
  }
  .close-btn:hover { color: var(--ink); }
  .dtabs {
    display: flex;
    gap: 1.25rem;
    padding: 0 1.25rem;
    border-bottom: 1px solid var(--line);
  }
  .dtabs button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 0.65rem 0;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    display: inline-flex;
    gap: 0.35rem;
  }
  .dtabs button.on {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }
  .dbody {
    flex: 1;
    overflow-y: auto;
    padding: 1rem 1.25rem 2rem;
    display: flex;
    flex-direction: column;
    gap: 0.8rem;
  }
  .subhead {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.6rem;
  }
  .back-btn {
    background: none;
    border: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    padding: 0;
  }
  .path-lbl {
    font-size: 12px;
    color: var(--ink2);
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .flist {
    display: flex;
    flex-direction: column;
  }
  .frow,
  .prow {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.65rem 0.5rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: none;
    color: var(--ink);
    font-size: var(--text-sm);
    text-align: left;
    cursor: pointer;
  }
  .frow:hover { background: var(--surf); }
  .frow.col,
  .prow {
    flex-direction: column;
    align-items: stretch;
    cursor: default;
  }
  .frow.col { cursor: pointer; }
  .crow-top {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .c-title { font-weight: 500; }
  .sm-txt { font-size: 12px; }
  .file-pre,
  .diff-pre {
    margin: 0;
    padding: 0.85rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 12.5px;
    line-height: 1.55;
    overflow-x: auto;
    white-space: pre-wrap;
    word-break: break-word;
    color: var(--ink2);
  }
  .editor,
  .in {
    width: 100%;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.6rem 0.75rem;
    font-size: var(--text-sm);
  }
  .add-box {
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
    padding: 0.8rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
  }
  .ed-foot {
    display: flex;
    justify-content: flex-end;
    gap: 0.5rem;
  }
  .cmsg {
    margin: 0;
    font-weight: 500;
    color: var(--ink);
  }
  .diff-file {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .diff-hd { font-size: 12px; color: var(--mut); }
  .dl.add { color: var(--ok); }
  .dl.del { color: var(--bad); }
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: 7px;
    font-weight: 600;
    cursor: pointer;
  }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    font-weight: 500;
    cursor: pointer;
  }
  .btn-sec:hover { border-color: var(--amber); color: var(--ink); }
  .sm { padding: 0.32rem 0.68rem; font-size: 12.5px; }
  .tab-hint {
    margin: -0.25rem 0 0;
    font-size: 12.5px;
    color: var(--mut);
    line-height: 1.5;
  }
  .cite-banner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    flex-wrap: wrap;
    padding: 0.48rem 0.72rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 8px;
    font-size: 12px;
    color: var(--ink2);
  }
  .cite-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
  }
  .cite-link:hover { text-decoration: underline; }
  .rlist {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
  }
  .rcp-item {
    border: 1px solid var(--line);
    border-radius: 10px;
    background: var(--surf);
    overflow: hidden;
  }
  .rcp-item.open {
    border-color: var(--amber-line);
  }
  .rcp-head {
    width: 100%;
    text-align: left;
    background: none;
    border: 0;
    padding: 0.7rem 0.85rem;
    color: var(--ink);
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .rcp-head:hover { background: var(--surf2); }
  .rcp-top {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .rcp-title {
    display: inline-flex;
    align-items: baseline;
    gap: 0.45rem;
    font-size: var(--text-sm);
    font-weight: 500;
    line-height: 1.45;
  }
  .rcp-chev { font-size: 12px; flex-shrink: 0; }
  .rcp-meta {
    display: flex;
    align-items: center;
    gap: 0.35rem;
    flex-wrap: wrap;
    font-size: 12px;
    color: var(--mut);
    padding-left: 0.85rem;
  }
  .rcp-body {
    padding: 0.25rem 0.65rem 0.7rem;
    border-top: 1px solid var(--line);
    background: var(--bg);
  }
  .rdot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    display: inline-block;
    flex-shrink: 0;
    transform: translateY(-1px);
  }
  .rdot.ok { background: var(--ok); }
  .rdot.bad { background: var(--bad); }
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
</style>
