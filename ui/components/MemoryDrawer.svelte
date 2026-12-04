<script lang="ts">
  import type {
    PulseSignal,
    RepoAnchorSummary,
    RepoBlob,
    RepoCommit,
    RepoTreeEntry,
    UnifiedFileDiff
  } from '../lib/types'
  import { operatorFetch, operatorJSON } from '../lib/api'
  import { agoUnix, decodeInline, fmtBytes, prettyMemoryName, shortHash, shortSha } from '../lib/format'

  interface Props {
    repo: string | null
    pulse: PulseSignal | null
    onClose: () => void
    onSell: (repo: string) => void
    onToast: (msg: string, isErr?: boolean) => void
    onRefresh: () => Promise<void>
  }

  let { repo, pulse, onClose, onSell, onToast, onRefresh }: Props = $props()

  let tab = $state<'files' | 'history' | 'proof'>('files')
  let branch = $state('main')
  let branches = $state<string[]>([])
  let commits = $state<RepoCommit[]>([])
  let anchors = $state<RepoAnchorSummary[]>([])
  let entries = $state<RepoTreeEntry[]>([])
  let blobs = $state<Record<string, RepoBlob>>({})
  let loading = $state(false)
  let busy = $state(false)

  // File view / inline edit
  let selectedPath = $state<string | null>(null)
  let editContent = $state('')
  let editing = $state(false)
  let addingNote = $state(false)
  let newPath = $state('')
  let newText = $state('')

  // History diff
  let selectedCommit = $state<RepoCommit | null>(null)
  let diffs = $state<UnifiedFileDiff[]>([])
  let diffLoading = $state(false)

  async function loadRepo(target: string, br: string) {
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
      }
      branch = data.branch || br || 'main'
      branches = data.branches ?? [branch]
      commits = data.commits ?? []
      anchors = data.anchors ?? []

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
    } finally {
      loading = false
    }
  }

  $effect(() => {
    if (repo) {
      tab = 'files'
      selectedPath = null
      selectedCommit = null
      editing = false
      addingNote = false
      void loadRepo(repo, 'main')
    }
  })

  let lastPulseSeq = 0
  $effect(() => {
    if (!repo || !pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    if (pulse.event === 'remember' || pulse.event === 'anchor' || pulse.event === 'repo_merge' || pulse.event === 'repo_import') {
      void loadRepo(repo, branch)
    }
  })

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
      <button type="button" class:on={tab === 'files'} onclick={() => { tab = 'files'; selectedPath = null }}>
        Files <span class="num">{entries.length}</span>
      </button>
      <button type="button" class:on={tab === 'history'} onclick={() => { tab = 'history'; selectedCommit = null }}>
        History <span class="num">{commits.length}</span>
      </button>
      <button type="button" class:on={tab === 'proof'} onclick={() => (tab = 'proof')}>
        Proof <span class="num">{anchors.length}</span>
      </button>
    </div>

    <div class="dbody">
      {#if loading}
        <p class="mut">Loading memory…</p>
      {:else if tab === 'files'}
        {#if selectedPath && activeEntry}
          <div class="subhead">
            <button type="button" class="back-btn" onclick={() => { selectedPath = null; editing = false }}>← All files</button>
            <span class="mono path-lbl">{activeEntry.path}</span>
            {#if !editing}
              <button type="button" class="btn-sec sm" onclick={() => { editContent = activeText; editing = true }}>Edit</button>
            {/if}
          </div>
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
                <button type="button" class="frow" onclick={() => (selectedPath = e.path)}>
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
      {:else}
        <div class="subhead">
          <span class="mut">{anchors.length} on-chain {anchors.length === 1 ? 'anchor' : 'anchors'}</span>
          <button type="button" class="btn-pri sm" disabled={busy} onclick={anchorNow}>
            {busy ? 'Anchoring…' : 'Anchor now'}
          </button>
        </div>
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
    color: #09090b;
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
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
</style>
