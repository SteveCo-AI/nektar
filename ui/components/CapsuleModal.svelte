<script lang="ts">
  import type { CapsuleInspectResult, RepoTreeEntry } from '../lib/types'
  import { operatorJSON } from '../lib/api'
  import { agoUnix, bytesToBase64, decodeInline, fmtBytes, shortSha } from '../lib/format'

  interface Props {
    file: File | null
    onClose: () => void
    onToast: (msg: string, isErr?: boolean) => void
    onRefresh: () => Promise<void>
    onImported?: (repoName: string) => void
  }

  let { file, onClose, onToast, onRefresh, onImported }: Props = $props()

  let loading = $state(false)
  let busy = $state(false)
  let err = $state('')
  let result = $state<CapsuleInspectResult | null>(null)
  let rawBase64 = $state('')
  let tab = $state<'files' | 'commits' | 'diff'>('files')
  let selectedEntry = $state<RepoTreeEntry | null>(null)
  let targetName = $state('')

  async function inspect(f: File) {
    loading = true
    err = ''
    result = null
    selectedEntry = null
    tab = 'files'
    try {
      const bytes = new Uint8Array(await f.arrayBuffer())
      rawBase64 = bytesToBase64(bytes)
      const r = await fetch('/v1/repos/inspect-capsule', {
        method: 'POST',
        headers: { 'content-type': 'application/octet-stream' },
        body: bytes
      })
      const data = (await r.json().catch(() => ({}))) as CapsuleInspectResult & { error?: string }
      if (!r.ok) {
        err = data.error ?? `Could not decode capsule (${r.status})`
        return
      }
      result = data
      targetName = data.repo || 'imported-capsule'
    } catch (e) {
      err = String(e)
    } finally {
      loading = false
    }
  }

  $effect(() => {
    if (file) void inspect(file)
    else {
      result = null
      err = ''
      rawBase64 = ''
    }
  })

  async function doImport(mergeIntoMain: boolean) {
    if (!result?.verification?.ok || !rawBase64 || busy) return
    const clean = targetName.trim()
    if (!clean) return
    busy = true
    try {
      const r = await operatorJSON(
        'POST',
        '/v1/repos/import',
        { capsuleBase64: rawBase64, targetRepo: clean, targetBranch: result.branch || 'main', mergeIntoMain },
        `Import capsule into ${clean}`
      )
      if (!r) return
      if (!r.ok) {
        onToast(r.data.error ?? `Import failed (${r.status})`, true)
        return
      }
      onToast(`Imported capsule into ${clean}`)
      await onRefresh()
      onClose()
      onImported?.(clean)
    } finally {
      busy = false
    }
  }

  const entries = $derived(result?.tree?.entries ?? [])
  const activeBlob = $derived(selectedEntry && result?.blobs ? result.blobs[selectedEntry.blobHash] : null)
</script>

{#if file}
  <div class="backdrop" role="presentation" onclick={onClose}></div>
  <div class="modal" role="dialog" aria-modal="true" aria-label="Capsule verification">
    <header class="mhead">
      <div>
        <h2>{file.name}</h2>
        {#if result}
          <span class="ver" class:ok={result.verification?.ok} class:bad={!result.verification?.ok}>
            {result.verification?.ok
              ? `Verified offline · ${result.verification.commitsVerified} revisions · ${result.verification.anchorsVerified} anchors`
              : result.verification?.reason || 'Verification failed'}
          </span>
        {/if}
      </div>
      <button type="button" class="close-btn" onclick={onClose} aria-label="Close">✕</button>
    </header>

    <div class="mbody">
      {#if loading}
        <p class="mut">Verifying Capsule signatures and Merkle proofs offline…</p>
      {:else if err}
        <p class="bad">{err}</p>
      {:else if result}
        <div class="tabs">
          <button type="button" class:on={tab === 'files'} onclick={() => { tab = 'files'; selectedEntry = null }}>Files ({entries.length})</button>
          <button type="button" class:on={tab === 'commits'} onclick={() => (tab = 'commits')}>History ({result.commits?.length ?? 0})</button>
          {#if result.localExists && (result.diffVsLocal?.length ?? 0) > 0}
            <button type="button" class:on={tab === 'diff'} onclick={() => (tab = 'diff')}>Diff vs local ({result.diffVsLocal?.length})</button>
          {/if}
        </div>

        {#if tab === 'files'}
          {#if selectedEntry}
            <button type="button" class="back" onclick={() => (selectedEntry = null)}>← Back to files</button>
            <pre class="pre mono">{activeBlob ? decodeInline(activeBlob.inline) : '(Binary blob)'}</pre>
          {:else}
            <div class="list">
              {#each entries as e (e.path)}
                <button type="button" class="row" onclick={() => (selectedEntry = e)}>
                  <span class="mono">{e.path}</span>
                  <span class="mut num">{fmtBytes(e.size)}</span>
                </button>
              {/each}
            </div>
          {/if}
        {:else if tab === 'commits'}
          <div class="list">
            {#each result.commits ?? [] as c (c.commitHash)}
              <div class="row static">
                <span>{c.message || 'Revision'}</span>
                <span class="mut mono">{shortSha(c.commitHash)} · {agoUnix(c.timestamp)}</span>
              </div>
            {/each}
          </div>
        {:else}
          <div class="list">
            {#each result.diffVsLocal ?? [] as d (d.path)}
              <div class="row static">
                <span class="mono">{d.path}</span>
                <span class="mut">{d.kind}</span>
              </div>
            {/each}
          </div>
        {/if}
      {/if}
    </div>

    {#if result?.verification?.ok}
      <footer class="mfoot">
        <input type="text" class="in" bind:value={targetName} placeholder="Target memory name" />
        <div class="fbtns">
          <button type="button" class="btn-sec" disabled={busy} onclick={() => void doImport(false)}>Import as copy</button>
          <button type="button" class="btn-pri" disabled={busy} onclick={() => void doImport(true)}>
            {busy ? 'Importing…' : 'Import & merge'}
          </button>
        </div>
      </footer>
    {/if}
  </div>
{/if}

<style>
  .backdrop {
    position: fixed;
    inset: 0;
    background: rgb(0 0 0 / 65%);
    z-index: 70;
  }
  .modal {
    position: fixed;
    top: 50%;
    left: 50%;
    transform: translate(-50%, -50%);
    width: min(640px, 94vw);
    max-height: 85vh;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: var(--radius-lg);
    z-index: 71;
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }
  .mhead {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    padding: 1rem 1.25rem;
    border-bottom: 1px solid var(--line);
  }
  h2 { margin: 0; font-size: 16px; }
  .ver { font-size: 12.5px; display: block; margin-top: 2px; }
  .close-btn {
    background: none;
    border: 0;
    color: var(--mut);
    font-size: 15px;
    cursor: pointer;
  }
  .mbody {
    flex: 1;
    overflow-y: auto;
    padding: 0.9rem 1.25rem;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .tabs {
    display: flex;
    gap: 1rem;
    border-bottom: 1px solid var(--line);
  }
  .tabs button {
    background: none;
    border: 0;
    border-bottom: 2px solid transparent;
    padding: 0.45rem 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .tabs button.on {
    color: var(--ink);
    font-weight: 600;
    border-bottom-color: var(--amber);
  }
  .list { display: flex; flex-direction: column; }
  .row {
    display: flex;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.6rem 0.4rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: none;
    color: var(--ink);
    font-size: var(--text-sm);
    text-align: left;
    cursor: pointer;
  }
  .row:hover:not(.static) { background: var(--surf2); }
  .row.static { cursor: default; }
  .back {
    background: none;
    border: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    text-align: left;
    padding: 0;
    cursor: pointer;
  }
  .pre {
    margin: 0;
    padding: 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 12.5px;
    overflow-x: auto;
    white-space: pre-wrap;
    color: var(--ink2);
  }
  .mfoot {
    padding: 0.9rem 1.25rem;
    border-top: 1px solid var(--line);
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .in {
    flex: 1;
    min-width: 160px;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.45rem 0.7rem;
    font-size: var(--text-sm);
  }
  .fbtns { display: flex; gap: 0.5rem; }
  .btn-pri {
    background: var(--amber);
    color: #09090b;
    border: 0;
    border-radius: 8px;
    padding: 0.45rem 0.9rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.45rem 0.85rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .ok { color: var(--ok); }
  .bad { color: var(--bad); }
  .mut { color: var(--mut); }
</style>
