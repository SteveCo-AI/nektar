<script lang="ts">
  import type {
    DrawerTarget,
    MemoryDrawerTab,
    PulseSignal,
    Receipt,
    RepoAnchorSummary,
    RepoBlob,
    RepoCommit,
    RepoTreeEntry,
    UnifiedFileDiff,
    VerifyReceiptPayload
  } from '../lib/types'
  import { operatorFetch, operatorJSON, postJSON } from '../lib/api'
  import { agoMs, agoUnix, decodeInline, firstLine, fmtBytes, fmtSats, prettyMemoryName, shortHash, shortSha } from '../lib/format'
  import ReceiptXRay from './ReceiptXRay.svelte'

  interface Props {
    target: DrawerTarget
    marketEnabled?: boolean
    fallbackReceipts?: Receipt[]
    pulse?: PulseSignal | null
    onNavigateTarget: (next: DrawerTarget, pushHistory?: boolean) => void
    onBack: () => void
    canBack: boolean
    backLabel: string
    onSell: (repo: string) => void
    onForget: (shard: string, seq: number) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onClose: () => void
  }

  let {
    target,
    marketEnabled = false,
    fallbackReceipts = [],
    pulse = null,
    onNavigateTarget,
    onBack,
    canBack,
    backLabel,
    onSell,
    onForget,
    onRefresh,
    onToast,
    onClose
  }: Props = $props()

  // Repo state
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

  // Inline Receipt X-Ray inside a Memory
  let expandedReceiptKey = $state<string | null>(null)
  let verifyCache = $state<Record<string, VerifyReceiptPayload>>({})
  let verifyLoadingKey = $state<string | null>(null)

  // Detail state (single receipt / feed fragment / deal / peer)
  let proofData = $state<Record<string, unknown> | null>(null)
  let verifyData = $state<VerifyReceiptPayload | null>(null)
  let showProof = $state(false)

  function receiptKey(r: Receipt): string {
    return r.token || r.url || `${r.seq}-${r.at ?? 0}`
  }

  const activeRepoName = $derived(target?.kind === 'repo' ? target.repo : null)

  const displayReceipts = $derived.by<Receipt[]>(() => {
    if (!activeRepoName) return []
    const seen = new Set<string>()
    const merged: Receipt[] = []
    for (const r of repoReceipts) {
      const k = receiptKey(r)
      if (!seen.has(k)) {
        seen.add(k)
        merged.push(r)
      }
    }
    for (const r of fallbackReceipts) {
      if (!r.shards.includes(activeRepoName)) continue
      const k = receiptKey(r)
      if (!seen.has(k)) {
        seen.add(k)
        merged.push(r)
      }
    }
    return merged.sort((a, b) => (b.at ?? 0) - (a.at ?? 0))
  })

  function findMatchingPath(list: RepoTreeEntry[], wanted: string | null | undefined): string | null {
    if (!wanted) return null
    const clean = wanted.trim().replace(/^\/+/, '')
    if (!clean) return null
    const exact = list.find((e) => e.path === clean || e.path.replace(/^\/+/, '') === clean)
    return exact ? exact.path : null
  }

  async function loadRepo(repoName: string, br: string, wantedPath: string | null = null) {
    loading = true
    try {
      const r = await fetch(`/v1/memories/${encodeURIComponent(repoName)}?branch=${encodeURIComponent(br)}`)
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
          const tr = await fetch(`/v1/memories/${encodeURIComponent(repoName)}/tree?commit=${encodeURIComponent(head)}`)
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

  $effect(() => {
    const t = target
    proofData = null
    verifyData = null
    showProof = false
    if (!t) return
    if (t.kind === 'repo') {
      tab = t.path ? 'files' : (t.tab ?? 'files')
      selectedPath = null
      openedFromCitation = false
      selectedCommit = null
      expandedReceiptKey = null
      editing = false
      addingNote = false
      void loadRepo(t.repo, 'main', t.path ?? null)
    } else if (t.kind === 'memory') {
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

  let lastPulseSeq = 0
  $effect(() => {
    if (!activeRepoName || !pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    if (
      pulse.event === 'remember' ||
      pulse.event === 'anchor' ||
      pulse.event === 'repo_merge' ||
      pulse.event === 'repo_import' ||
      pulse.event === 'receipt' ||
      pulse.event === 'grounded'
    ) {
      void loadRepo(activeRepoName, branch)
    }
  })

  const activeEntry = $derived(entries.find((e) => e.path === selectedPath) ?? null)
  const activeBlob = $derived(activeEntry ? blobs[activeEntry.blobHash] : null)
  const activeText = $derived(activeBlob ? decodeInline(activeBlob.inline) : '')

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

  function openCitedSource(shard: string, path?: string) {
    if (activeRepoName && shard === activeRepoName) {
      const match = findMatchingPath(entries, path ?? null)
      tab = 'files'
      editing = false
      selectedPath = match
      openedFromCitation = Boolean(match)
      return
    }
    onNavigateTarget({ kind: 'repo', repo: shard, path: path ?? null, tab: 'files', seq: Date.now() }, true)
  }

  async function inspectCommit(c: RepoCommit) {
    if (!activeRepoName) return
    selectedCommit = c
    diffLoading = true
    diffs = []
    try {
      const parent = c.parents?.[0]?.commitHash ?? ''
      const url = parent
        ? `/v1/memories/${encodeURIComponent(activeRepoName)}/diff?base=${encodeURIComponent(parent)}&head=${encodeURIComponent(c.commitHash)}`
        : `/v1/memories/${encodeURIComponent(activeRepoName)}/diff?head=${encodeURIComponent(c.commitHash)}`
      const r = await fetch(url)
      if (r.ok) {
        const j = (await r.json()) as { files?: UnifiedFileDiff[]; patch?: UnifiedFileDiff[] }
        diffs = j.files ?? j.patch ?? []
      }
    } finally {
      diffLoading = false
    }
  }

  async function saveEdit() {
    if (!activeRepoName || !selectedPath || busy) return
    busy = true
    try {
      const r = await fetch(`/v1/memories/${encodeURIComponent(activeRepoName)}/file`, {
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
      await loadRepo(activeRepoName, branch)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function addFile() {
    if (!activeRepoName || !newPath.trim() || !newText.trim() || busy) return
    busy = true
    try {
      const path = newPath.trim().replace(/^\/+/, '')
      const r = await fetch(`/v1/memories/${encodeURIComponent(activeRepoName)}/file`, {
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
      await loadRepo(activeRepoName, branch)
      await onRefresh()
    } finally {
      busy = false
    }
  }

  async function revertTo(commitHash: string) {
    if (!activeRepoName || busy) return
    busy = true
    try {
      const r = await operatorJSON(
        'POST',
        `/v1/memories/${encodeURIComponent(activeRepoName)}/revert`,
        { branch, commit: commitHash },
        `Revert ${activeRepoName}`
      )
      if (!r) return
      if (!r.ok) onToast(r.data.error ?? 'Revert failed', true)
      else {
        onToast(`Reverted ${shortSha(commitHash)}`)
        await loadRepo(activeRepoName, branch)
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function anchorNow() {
    if (!activeRepoName || busy) return
    busy = true
    try {
      const r = await operatorJSON('POST', '/v1/tools/anchor', { shard: activeRepoName }, `Anchor ${activeRepoName}`)
      if (!r) return
      if (!r.ok) onToast(r.data.error ?? 'Anchor failed', true)
      else {
        onToast(`Anchored ${prettyMemoryName(activeRepoName)}`)
        await loadRepo(activeRepoName, branch)
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function exportCapsule() {
    if (!activeRepoName || busy) return
    busy = true
    try {
      const url = `/v1/memories/${encodeURIComponent(activeRepoName)}/capsule?branch=${encodeURIComponent(branch)}`
      const r = await operatorFetch('GET', url, undefined, `Export ${activeRepoName}.nkt Capsule`)
      if (!r || !r.ok) {
        onToast('Capsule export failed', true)
        return
      }
      const blob = await r.blob()
      const a = document.createElement('a')
      a.href = URL.createObjectURL(blob)
      a.download = `${activeRepoName}.nkt`
      a.click()
      URL.revokeObjectURL(a.href)
      onToast(`Exported ${activeRepoName}.nkt`)
    } finally {
      busy = false
    }
  }

  async function copy(val: string, label: string) {
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast(`${label} copied`)
  }

  function onKey(e: KeyboardEvent) {
    if (e.key === 'Escape' && target) onClose()
  }
</script>

<svelte:window onkeydown={onKey} />

{#if target}
  <div class="backdrop" role="presentation" onclick={onClose}></div>
  <aside class="drawer" class:wide={target.kind === 'repo'} aria-label="Inspector">
    <header class="dhead">
      <div class="dtitle-col">
        {#if canBack}
          <button type="button" class="back-pill" onclick={onBack}>← Back to {backLabel}</button>
        {/if}
        <div class="dtitle">
          <h2>
            {#if target.kind === 'repo'}
              {prettyMemoryName(target.repo)}
            {:else if target.kind === 'memory'}
              {prettyMemoryName(target.item.shard)}
            {:else if target.kind === 'receipt'}
              {(target.item.token ?? '').startsWith('nektarx1.') || verifyData?.kind === 'box' ? 'Box Receipt' : 'Memory Receipt'}
            {:else if target.kind === 'deal'}
              Deal
            {:else}
              {target.item.handle || 'Network peer'}
            {/if}
          </h2>
          {#if target.kind === 'repo' && branches.length > 1}
            <select
              class="br-sel"
              value={branch}
              onchange={(e) => {
                const b = e.currentTarget.value
                branch = b
                void loadRepo(target.repo, b)
              }}
            >
              {#each branches as b}<option value={b}>{b}</option>{/each}
            </select>
          {/if}
        </div>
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

      <div class="dacts">
        {#if target.kind === 'repo'}
          {#if marketEnabled}
            <button type="button" class="btn-sec sm" onclick={() => onSell(target.repo)}>Sell</button>
          {/if}
          <button type="button" class="btn-sec sm" disabled={busy} onclick={exportCapsule}>Export .nkt</button>
        {:else if target.kind === 'memory'}
          <button
            type="button"
            class="btn-sec sm danger"
            onclick={() => {
              const { shard, seq } = target.item
              onClose()
              onForget(shard, seq)
            }}
          >
            Forget
          </button>
        {/if}
        <button type="button" class="close-btn" onclick={onClose} aria-label="Close">✕</button>
      </div>
    </header>

    {#if target.kind === 'repo'}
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
    {/if}

    <div class="dbody">
      {#if target.kind === 'repo'}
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
            <p class="mut">No AI answers have cited this Memory yet. Ask a question in Memories or from a connected AI app to generate a verifiable Receipt.</p>
          {:else}
            <div class="rlist">
              {#each displayReceipts as r (receiptKey(r))}
                {@const key = receiptKey(r)}
                {@const isOpen = expandedReceiptKey === key}
                {@const otherShards = r.shards.filter((sh) => sh !== activeRepoName)}
                <div class="rcp-item" class:open={isOpen}>
                  <button type="button" class="rcp-head" onclick={() => void toggleReceipt(r)} aria-expanded={isOpen}>
                    <div class="rcp-top">
                      <span class="rcp-title">
                        <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                        <span>{firstLine(r.answer || `Verified answer citing ${prettyMemoryName(activeRepoName ?? '')}`, 110)}</span>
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
                          onOpenSource={openCitedSource}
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
      {:else if target.kind === 'receipt'}
        {#if loading}
          <p class="mut">Verifying receipt…</p>
        {:else if verifyData}
          <ReceiptXRay
            data={verifyData}
            token={target.item.token ?? ''}
            verifyUrl={target.item.url ?? ''}
            compact
            onOpenSource={openCitedSource}
            {onToast}
          />
        {:else}
          <p class="body-txt">{target.item.answer || 'Receipt details unavailable.'}</p>
          {#if target.item.shards.length > 0}
            <div class="cite-pills">
              <span class="mut">From</span>
              {#each target.item.shards as sh}
                <button type="button" class="pill-btn" onclick={() => openCitedSource(sh)}>
                  {prettyMemoryName(sh)} →
                </button>
              {/each}
            </div>
          {/if}
          {#if target.item.url}
            <button type="button" class="btn-sec sm" onclick={() => void copy(target.item.url, 'Verify URL')}>Copy verify link</button>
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
    width: min(490px, 100vw);
    background: var(--bg);
    border-left: 1px solid var(--line);
    z-index: 66;
    display: flex;
    flex-direction: column;
  }
  .drawer.wide {
    width: min(580px, 100vw);
  }
  .dhead {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.95rem 1.25rem;
    border-bottom: 1px solid var(--line);
  }
  .dtitle-col {
    display: flex;
    flex-direction: column;
    gap: 0.2rem;
    min-width: 0;
  }
  .back-pill {
    width: fit-content;
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: 12px;
    font-weight: 600;
    cursor: pointer;
  }
  .back-pill:hover { text-decoration: underline; }
  .dtitle {
    display: flex;
    align-items: center;
    gap: 0.55rem;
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
  .dsub { font-size: 12px; color: var(--mut); }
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
    gap: 0.85rem;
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
  .flist { display: flex; flex-direction: column; }
  .frow, .prow {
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
  .frow.col, .prow { flex-direction: column; align-items: stretch; cursor: default; }
  .frow.col { cursor: pointer; }
  .crow-top { display: flex; justify-content: space-between; gap: 0.5rem; }
  .c-title { font-weight: 500; }
  .sm-txt { font-size: 12px; }
  .file-pre, .diff-pre {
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
  .editor, .in {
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
  .ed-foot { display: flex; justify-content: flex-end; gap: 0.5rem; }
  .cmsg { margin: 0; font-weight: 500; color: var(--ink); }
  .diff-file { display: flex; flex-direction: column; gap: 0.35rem; }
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
  .btn-sec.danger:hover { border-color: var(--bad); color: var(--bad); }
  .sm { padding: 0.32rem 0.68rem; font-size: 12.5px; }
  .tab-hint { margin: -0.25rem 0 0; font-size: 12.5px; color: var(--mut); line-height: 1.5; }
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
  .cite-link { background: none; border: 0; padding: 0; color: var(--amber); font-size: 12px; font-weight: 600; cursor: pointer; }
  .cite-link:hover { text-decoration: underline; }
  .rlist { display: flex; flex-direction: column; gap: 0.5rem; }
  .rcp-item { border: 1px solid var(--line); border-radius: 10px; background: var(--surf); overflow: hidden; }
  .rcp-item.open { border-color: var(--amber-line); }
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
  .rcp-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 0.5rem; }
  .rcp-title { display: inline-flex; align-items: baseline; gap: 0.45rem; font-size: var(--text-sm); font-weight: 500; line-height: 1.45; }
  .rcp-chev { font-size: 12px; flex-shrink: 0; }
  .rcp-meta { display: flex; align-items: center; gap: 0.35rem; flex-wrap: wrap; font-size: 12px; color: var(--mut); padding-left: 0.85rem; }
  .rcp-body { padding: 0.25rem 0.65rem 0.7rem; border-top: 1px solid var(--line); background: var(--bg); }
  .rdot { width: 7px; height: 7px; border-radius: 50%; background: var(--amber); display: inline-block; flex-shrink: 0; transform: translateY(-1px); }
  .rdot.ok { background: var(--ok); }
  .rdot.bad { background: var(--bad); }
  .meta-line { font-size: var(--text-sm); color: var(--mut); display: flex; gap: 0.4rem; flex-wrap: wrap; }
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
  .cite-pills { display: flex; align-items: center; gap: 0.4rem; flex-wrap: wrap; font-size: var(--text-sm); }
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
  .proof-toggle { background: none; border: 0; padding: 0; color: var(--mut); font-size: 12.5px; text-align: left; cursor: pointer; }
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
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
</style>
