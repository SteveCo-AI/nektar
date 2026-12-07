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
  import { downloadReceiptBundle, operatorFetch, operatorJSON, postJSON, proveReceiptBundle } from '../lib/api'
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
  let tab = $state<MemoryDrawerTab>('lineage')
  let branch = $state('main')
  let branches = $state<string[]>([])
  let commits = $state<RepoCommit[]>([])
  let anchors = $state<RepoAnchorSummary[]>([])
  let repoReceipts = $state<Receipt[]>([])
  let entries = $state<RepoTreeEntry[]>([])
  let blobs = $state<Record<string, RepoBlob>>({})
  let loading = $state(false)
  let busy = $state(false)
  let proving = $state(false)

  // File view / inline edit
  let selectedPath = $state<string | null>(null)
  let openedFromCitation = $state(false)
  let editContent = $state('')
  let editing = $state(false)
  let addingNote = $state(false)
  let newPath = $state('')
  let newText = $state('')

  // Commit diff inspector (inside Lineage)
  let selectedCommit = $state<RepoCommit | null>(null)
  let diffs = $state<UnifiedFileDiff[]>([])
  let diffLoading = $state(false)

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

  type AnchorGroup = {
    anchor: RepoAnchorSummary
    commits: RepoCommit[]
  }

  const lineageGroups = $derived.by(() => {
    const unanchored: RepoCommit[] = []
    const sortedAnchors = [...anchors].sort((a, b) => b.n - a.n)
    const byTx = new Map<string, RepoCommit[]>()
    const byN = new Map<number, RepoCommit[]>()
    const orphanAnchored: RepoCommit[] = []

    for (const a of sortedAnchors) {
      if (a.txid) byTx.set(a.txid, [])
      byN.set(a.n, [])
    }

    for (const c of commits) {
      if (!c.anchorTxid) {
        unanchored.push(c)
        continue
      }
      const txBucket = byTx.get(c.anchorTxid)
      if (txBucket) {
        txBucket.push(c)
        continue
      }
      const nBucket = c.anchorN >= 0 ? byN.get(c.anchorN) : undefined
      if (nBucket) {
        nBucket.push(c)
        continue
      }
      orphanAnchored.push(c)
    }

    const batches: AnchorGroup[] = sortedAnchors.map((a) => {
      const list = [...(a.txid ? (byTx.get(a.txid) ?? []) : []), ...(byN.get(a.n) ?? [])]
      const seen = new Set<string>()
      const deduped = list.filter((c) => {
        if (seen.has(c.commitHash)) return false
        seen.add(c.commitHash)
        return true
      })
      return { anchor: a, commits: deduped }
    })

    return { unanchored, batches, orphanAnchored }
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
      tab = t.path ? 'files' : (t.tab ?? 'lineage')
      selectedPath = null
      openedFromCitation = false
      selectedCommit = null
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

  function openCitedSource(shard: string, path?: string) {
    if (activeRepoName && shard === activeRepoName) {
      const match = findMatchingPath(entries, path ?? null)
      tab = 'files'
      editing = false
      selectedPath = match
      openedFromCitation = Boolean(match)
      return
    }
    onNavigateTarget({ kind: 'repo', repo: shard, path: path ?? null, tab: path ? 'files' : 'lineage', seq: Date.now() }, true)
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

  async function exportEntryReceipt(shard: string, seq: number) {
    if (proving) return
    proving = true
    try {
      const res = await proveReceiptBundle({ memory: shard, seq })
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not export receipt bundle', true)
        return
      }
      const fname = downloadReceiptBundle(res.bundle, `${shard}-${seq}`)
      onToast(`Downloaded ${fname}`)
    } finally {
      proving = false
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
        selectedCommit = null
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
              {prettyMemoryName(target.item.shard)} #{target.item.seq}
            {:else if target.kind === 'receipt'}
              {(target.item.token ?? '').startsWith('nektarx1.') || verifyData?.kind === 'box' ? 'Box receipt' : 'Memory receipt'}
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
              : 'Cryptographic receipt linking an answer to cited Memory entries'}
          </span>
        {:else if target.kind === 'memory'}
          <span class="dsub">Recorded Memory entry</span>
        {:else if target.kind === 'repo'}
          <span class="dsub">{commits.length} revisions · {anchors.length} BSV anchors · {displayReceipts.length} citing receipts</span>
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
            class="btn-pri sm"
            disabled={proving}
            onclick={() => void exportEntryReceipt(target.item.shard, target.item.seq)}
          >
            {proving ? 'Proving…' : 'Prove .receipt.json'}
          </button>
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
        <button type="button" class:on={tab === 'lineage'} onclick={() => { tab = 'lineage'; selectedCommit = null }}>
          Lineage <span class="num">{commits.length}</span>
        </button>
        <button type="button" class:on={tab === 'files'} onclick={() => { tab = 'files'; selectedPath = null; openedFromCitation = false }}>
          Files <span class="num">{entries.length}</span>
        </button>
      </div>
    {/if}

    <div class="dbody">
      {#if target.kind === 'repo'}
        {#if loading}
          <p class="mut">Loading memory…</p>
        {:else if tab === 'lineage'}
          {#if selectedCommit}
            <div class="subhead">
              <button type="button" class="back-btn" onclick={() => (selectedCommit = null)}>← Back to lineage</button>
              <span class="mono sm-txt">{shortSha(selectedCommit.commitHash)}</span>
              <div class="sub-acts">
                {#if selectedCommit.seq && selectedCommit.seq > 0}
                  <button
                    type="button"
                    class="btn-sec sm"
                    disabled={proving}
                    onclick={() => void exportEntryReceipt(target.repo, selectedCommit!.seq!)}
                  >
                    {proving ? 'Proving…' : 'Prove'}
                  </button>
                {/if}
                <button type="button" class="btn-sec sm" disabled={busy} onclick={() => revertTo(selectedCommit!.commitHash)}>
                  Revert
                </button>
              </div>
            </div>
            <p class="cmsg">{selectedCommit.message || 'Memory update'}</p>
            {#if selectedCommit.anchorTxid}
              <div class="commit-anchor mono">
                Anchored in batch #{selectedCommit.anchorN} · tx {shortHash(selectedCommit.anchorTxid, 14, 8)}
              </div>
            {:else}
              <div class="commit-anchor mut">Not yet anchored in a BSV batch.</div>
            {/if}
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
          {:else}
            <div class="subhead">
              <span class="mut">
                {anchors.length} BSV {anchors.length === 1 ? 'batch' : 'batches'} · {lineageGroups.unanchored.length} unanchored
              </span>
              <button type="button" class="btn-pri sm" disabled={busy} onclick={anchorNow}>
                {busy ? 'Anchoring…' : 'Anchor now'}
              </button>
            </div>

            {#if lineageGroups.unanchored.length > 0}
              <section class="lgroup">
                <header class="lg-head">
                  <span class="lg-title">
                    <span class="ldot draft"></span>
                    Queued for next BSV batch
                  </span>
                  <span class="mut sm-txt">{lineageGroups.unanchored.length} pending</span>
                </header>
                <div class="flist">
                  {#each lineageGroups.unanchored as c (c.commitHash)}
                    <button type="button" class="frow col" onclick={() => void inspectCommit(c)}>
                      <div class="crow-top">
                        <span class="c-title">{c.message || 'Memory revision'}</span>
                        <span class="mut sm-txt">{agoUnix(c.timestamp)}</span>
                      </div>
                      <span class="mut mono sm-txt">
                        {shortSha(c.commitHash)}{c.seq ? ` · #${c.seq}` : ''} · Click for diff
                      </span>
                    </button>
                  {/each}
                </div>
              </section>
            {/if}

            {#if lineageGroups.batches.length === 0 && lineageGroups.unanchored.length === 0}
              <p class="mut">No revisions recorded in this Memory yet.</p>
            {:else}
              {#each lineageGroups.batches as grp (grp.anchor.n)}
                <section class="lgroup">
                  <header class="lg-head">
                    <span class="lg-title">
                      <span class="ldot" class:ok={grp.anchor.settled} class:amber={!grp.anchor.settled}></span>
                      Anchor #{grp.anchor.n}
                      <span class="lg-status" class:ok={grp.anchor.settled} class:amber={!grp.anchor.settled}>
                        {grp.anchor.settled && grp.anchor.blockHeight > 0
                          ? `Block ${grp.anchor.blockHeight}`
                          : grp.anchor.settled
                            ? 'Block anchored'
                            : 'Broadcast'}
                      </span>
                    </span>
                    <button
                      type="button"
                      class="tx-copy mono"
                      title="Copy anchor txid"
                      onclick={() => void copy(grp.anchor.txid, 'Anchor txid')}
                    >
                      {shortHash(grp.anchor.txid, 10, 6)}
                    </button>
                  </header>
                  {#if grp.commits.length > 0}
                    <div class="flist">
                      {#each grp.commits as c (c.commitHash)}
                        <button type="button" class="frow col" onclick={() => void inspectCommit(c)}>
                          <div class="crow-top">
                            <span class="c-title">{c.message || 'Memory revision'}</span>
                            <span class="mut sm-txt">{agoUnix(c.timestamp)}</span>
                          </div>
                          <span class="mut mono sm-txt">
                            {shortSha(c.commitHash)}{c.seq ? ` · #${c.seq}` : ''} · View diff
                          </span>
                        </button>
                      {/each}
                    </div>
                  {:else}
                    <p class="lg-empty mut">
                      Merkle root sealed for {grp.anchor.size} {grp.anchor.size === 1 ? 'entry' : 'entries'} ({agoUnix(grp.anchor.createdAt)}).
                    </p>
                  {/if}
                </section>
              {/each}

              {#if lineageGroups.orphanAnchored.length > 0}
                <section class="lgroup">
                  <header class="lg-head">
                    <span class="lg-title"><span class="ldot ok"></span> Earlier anchored revisions</span>
                  </header>
                  <div class="flist">
                    {#each lineageGroups.orphanAnchored as c (c.commitHash)}
                      <button type="button" class="frow col" onclick={() => void inspectCommit(c)}>
                        <div class="crow-top">
                          <span class="c-title">{c.message || 'Memory revision'}</span>
                          <span class="mut sm-txt">{agoUnix(c.timestamp)}</span>
                        </div>
                        <span class="mut mono sm-txt">{shortSha(c.commitHash)} · {shortHash(c.anchorTxid ?? '', 10, 6)}</span>
                      </button>
                    {/each}
                  </div>
                </section>
              {/if}
            {/if}

            <section class="rcp-sec">
              <header class="sec-hd">
                <h3>Citing receipts</h3>
                <span class="mut sm-txt num">{displayReceipts.length}</span>
              </header>
              {#if displayReceipts.length === 0}
                <p class="mut sm-txt">No grounded answers have cited this Memory yet.</p>
              {:else}
                <div class="flist">
                  {#each displayReceipts as r (receiptKey(r))}
                    {@const otherShards = r.shards.filter((sh) => sh !== activeRepoName)}
                    <button
                      type="button"
                      class="frow col"
                      onclick={() => onNavigateTarget({ kind: 'receipt', item: r }, true)}
                    >
                      <div class="crow-top">
                        <span class="rcp-title">
                          <span class="rdot" class:ok={r.verdict === 'green' || r.anchored} class:bad={r.verdict === 'red'}></span>
                          <span>{firstLine(r.answer || `Verified answer citing ${prettyMemoryName(activeRepoName ?? '')}`, 100)}</span>
                        </span>
                        <span class="mut sm-txt">Inspect →</span>
                      </div>
                      <div class="rcp-meta">
                        <span class:ok={r.verdict === 'green' || r.anchored}>
                          {r.anchored ? 'Anchored' : 'Signed draft'}
                        </span>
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
                  {/each}
                </div>
              {/if}
            </section>
          {/if}
        {:else}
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
                <span>Opened from a cited receipt</span>
                <button type="button" class="cite-link" onclick={() => (tab = 'lineage')}>
                  View lineage & receipts →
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
          <span class:ok={target.item.settled} class:amber={!target.item.settled && Boolean(target.item.anchorTxid)}>
            {#if target.item.settled && target.item.blockHeight}
              Block {target.item.blockHeight}
            {:else if target.item.settled}
              Block anchored
            {:else if target.item.anchorTxid}
              Broadcast (SPV ancestry)
            {:else}
              Signed draft (queued for 20s batch)
            {/if}
          </span>
          {#if target.item.createdAt}<span>· {agoUnix(target.item.createdAt)}</span>{/if}
          <button
            type="button"
            class="cite-link"
            onclick={() => onNavigateTarget({ kind: 'repo', repo: target.item.shard, tab: 'lineage', seq: Date.now() }, true)}
          >
            Open Memory lineage →
          </button>
        </div>
        <div class="prose">{target.item.text}</div>
        <button type="button" class="proof-toggle" onclick={() => (showProof = !showProof)}>
          {showProof ? 'Hide cryptographic proof ▾' : 'Cryptographic proof ▸'}
        </button>
        {#if showProof}
          <dl class="kv mono">
            <dt>Memory</dt><dd>{target.item.shard} #{target.item.seq}</dd>
            {#if target.item.anchorTxid}<dt>Anchor TX</dt><dd>{shortHash(target.item.anchorTxid, 18, 10)}</dd>{/if}
            {#if target.item.blockHeight}<dt>Block</dt><dd>{target.item.blockHeight}</dd>{/if}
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
    gap: 1.35rem;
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
    transition: color 160ms cubic-bezier(0.22, 1, 0.36, 1), border-color 160ms cubic-bezier(0.22, 1, 0.36, 1);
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
    gap: 0.9rem;
  }
  .subhead {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.6rem;
    flex-wrap: wrap;
  }
  .sub-acts { display: flex; align-items: center; gap: 0.4rem; }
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
  .lgroup {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
    padding-top: 0.65rem;
    gap: 0.25rem;
  }
  .lg-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.6rem;
    padding-bottom: 0.2rem;
  }
  .lg-title {
    display: inline-flex;
    align-items: center;
    gap: 0.45rem;
    font-size: var(--text-sm);
    font-weight: 600;
    color: var(--ink);
  }
  .lg-status { font-weight: 500; font-size: 12px; }
  .ldot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut2);
    display: inline-block;
    flex-shrink: 0;
  }
  .ldot.ok { background: var(--ok); }
  .ldot.amber { background: var(--amber); }
  .ldot.draft { background: var(--mut2); }
  .tx-copy {
    background: none;
    border: 0;
    padding: 0;
    font-size: 12px;
    color: var(--mut);
    cursor: pointer;
  }
  .tx-copy:hover { color: var(--amber); text-decoration: underline; }
  .lg-empty { margin: 0.15rem 0 0.35rem 1.1rem; font-size: 12.5px; }
  .commit-anchor { font-size: 12px; color: var(--mut); }
  .rcp-sec {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
    border-top: 1px solid var(--line);
    padding-top: 0.85rem;
    margin-top: 0.25rem;
  }
  .sec-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .sec-hd h3 {
    margin: 0;
    font-size: var(--text-sm);
    font-weight: 600;
    color: var(--ink);
  }
  .flist { display: flex; flex-direction: column; }
  .frow {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.6rem 0.45rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: none;
    color: var(--ink);
    font-size: var(--text-sm);
    text-align: left;
    cursor: pointer;
    transition: background-color 150ms cubic-bezier(0.22, 1, 0.36, 1);
  }
  .frow:hover { background: var(--surf); }
  .frow.col { flex-direction: column; align-items: stretch; gap: 0.22rem; }
  .crow-top { display: flex; justify-content: space-between; align-items: baseline; gap: 0.6rem; }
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
    transition: opacity 150ms cubic-bezier(0.22, 1, 0.36, 1);
  }
  .btn-pri:disabled { opacity: 0.55; cursor: default; }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    font-weight: 500;
    cursor: pointer;
    transition: border-color 150ms cubic-bezier(0.22, 1, 0.36, 1), color 150ms cubic-bezier(0.22, 1, 0.36, 1);
  }
  .btn-sec:hover { border-color: var(--amber); color: var(--ink); }
  .btn-sec.danger:hover { border-color: var(--bad); color: var(--bad); }
  .sm { padding: 0.32rem 0.68rem; font-size: 12.5px; }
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
  .rcp-title { display: inline-flex; align-items: baseline; gap: 0.45rem; font-size: var(--text-sm); font-weight: 500; line-height: 1.45; }
  .rcp-meta { display: flex; align-items: center; gap: 0.35rem; flex-wrap: wrap; font-size: 12px; color: var(--mut); padding-left: 0.85rem; }
  .rdot { width: 7px; height: 7px; border-radius: 50%; background: var(--amber); display: inline-block; flex-shrink: 0; transform: translateY(-1px); }
  .rdot.ok { background: var(--ok); }
  .rdot.bad { background: var(--bad); }
  .meta-line { font-size: var(--text-sm); color: var(--mut); display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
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
