<script lang="ts">
  import { operatorJSON } from '../lib/api'
  import type { WatchedRepoInfo } from '../lib/types'

  interface IngestPreviewFile {
    path: string
    size: number
    estimatedChunks: number
    unchanged?: boolean
  }

  interface IngestBlockedFile {
    path: string
    reason: string
    blockedRules?: string[]
  }

  interface IngestResult {
    ok: boolean
    dryRun?: boolean
    repo: string
    branch: string
    scannedFiles: number
    totalBytes: number
    committedFiles: number
    createdFragments: number
    redactedPii?: number
    previews?: IngestPreviewFile[]
    blockedFiles?: IngestBlockedFile[]
    truthNote?: string
  }

  interface Props {
    open: boolean
    initialFiles?: File[]
    watchedRepos?: WatchedRepoInfo[]
    treasuryFunded?: boolean
    onClose: () => void
    onToast: (msg: string, isErr?: boolean) => void
    onRefresh: () => Promise<void>
    onOpenRepo: (repo: string) => void
  }

  let {
    open,
    initialFiles = [],
    watchedRepos = [],
    treasuryFunded = false,
    onClose,
    onToast,
    onRefresh,
    onOpenRepo
  }: Props = $props()

  let sub = $state<'files' | 'source' | 'watch'>('files')
  let pickedFiles = $state<File[]>([])
  let sourceInput = $state('')
  let targetRepo = $state('')
  let scrubPrivate = $state(true)
  let watchDir = $state('.')
  let busy = $state(false)
  let errMsg = $state('')
  let preview = $state<IngestResult | null>(null)
  let filePickerEl = $state<HTMLInputElement | null>(null)

  $effect(() => {
    if (open) {
      errMsg = ''
      preview = null
      if (initialFiles.length > 0) {
        sub = 'files'
        pickedFiles = [...initialFiles]
      }
    }
  })

  async function sha256Hex(buf: ArrayBuffer): Promise<string> {
    if (!crypto?.subtle) return ''
    const dig = await crypto.subtle.digest('SHA-256', buf)
    return Array.from(new Uint8Array(dig))
      .map((b) => b.toString(16).padStart(2, '0'))
      .join('')
  }

  async function buildExtractedDocs(files: File[]) {
    const out: Array<{ path: string; sourceSha256?: string; markdown: string; mediaType?: string }> = []
    for (const f of files.slice(0, 32)) {
      const buf = await f.arrayBuffer()
      const sha = await sha256Hex(buf)
      const txt = new TextDecoder('utf-8', { fatal: false }).decode(buf)
      if (!txt.trim()) continue
      out.push({
        path: f.name,
        sourceSha256: sha || undefined,
        markdown: txt,
        mediaType: f.type || 'text/plain'
      })
    }
    return out
  }

  async function runIngest(dryRun: boolean) {
    busy = true
    errMsg = ''
    try {
      const payload: Record<string, unknown> = {
        dryRun,
        scrubPrivate,
        autoAnchor: !dryRun && treasuryFunded
      }
      if (targetRepo.trim()) payload.repo = targetRepo.trim()

      if (sub === 'files') {
        if (pickedFiles.length === 0) {
          errMsg = 'Drop or select at least one text, Markdown, JSON, or code file.'
          return
        }
        const docs = await buildExtractedDocs(pickedFiles)
        if (docs.length === 0) {
          errMsg = 'Selected files appear empty or unreadable as UTF-8 text.'
          return
        }
        payload.extractedDocs = docs
      } else {
        if (!sourceInput.trim()) {
          errMsg = 'Enter an https:// URL or local folder/file path.'
          return
        }
        payload.source = sourceInput.trim()
      }

      const res = await operatorJSON<IngestResult>('POST', '/v1/tools/ingest', payload, 'Universal Memory Ingestion')
      if (!res) return
      if (!res.ok) {
        errMsg = res.data.error ?? `Ingest failed (${res.status})`
        return
      }
      if (dryRun) {
        preview = res.data
      } else {
        const repo = res.data.repo
        onToast(`Ingested ${res.data.createdFragments} chunks into #${repo} ✓`)
        await onRefresh()
        onClose()
        if (repo) onOpenRepo(repo)
      }
    } catch (e) {
      errMsg = e instanceof Error ? e.message : String(e)
    } finally {
      busy = false
    }
  }

  async function runWatch(dir: string, unwatch = false) {
    busy = true
    errMsg = ''
    try {
      const res = await operatorJSON<{ stats?: { shard: string; filesIndexed: number; symbolsIndexed: number } }>(
        'POST',
        '/v1/tools/watchWorkspace',
        { dir: dir.trim() || '.', unwatch },
        unwatch ? 'Unwatch Git workspace' : 'Index & watch Git workspace AST'
      )
      if (!res) return
      if (!res.ok) {
        errMsg = res.data.error ?? `Workspace action failed (${res.status})`
        return
      }
      if (unwatch) {
        onToast(`Unwatched ${dir}`)
      } else {
        const st = res.data.stats
        onToast(
          st
            ? `Indexed ${st.filesIndexed} files · ${st.symbolsIndexed} AST symbols → #${st.shard} ✓`
            : `Watching workspace ${dir} ✓`
        )
      }
      await onRefresh()
      if (!unwatch && res.data.stats?.shard) {
        onClose()
        onOpenRepo(res.data.stats.shard)
      }
    } catch (e) {
      errMsg = e instanceof Error ? e.message : String(e)
    } finally {
      busy = false
    }
  }
</script>

{#if open}
  <!-- svelte-ignore a11y_click_events_have_key_events -->
  <!-- svelte-ignore a11y_no_static_element_interactions -->
  <div class="overlay" onclick={onClose}>
    <div class="modal" onclick={(e) => e.stopPropagation()}>
      <div class="mhead">
        <div>
          <h3>Ingest into Memory</h3>
          <p>Chunk files, vaults, URLs, or live-watch a Git codebase with fail-closed secret scrubbing.</p>
        </div>
        <button class="xbtn" onclick={onClose} aria-label="Close">×</button>
      </div>

      <div class="tabs">
        <button type="button" class:on={sub === 'files'} onclick={() => { sub = 'files'; preview = null }}>
          Files ({pickedFiles.length})
        </button>
        <button type="button" class:on={sub === 'source'} onclick={() => { sub = 'source'; preview = null }}>
          URL / Folder
        </button>
        <button type="button" class:on={sub === 'watch'} onclick={() => { sub = 'watch'; preview = null }}>
          Watch Git Repo ({watchedRepos.length})
        </button>
      </div>

      <div class="mbody">
        {#if sub === 'files'}
          <input
            bind:this={filePickerEl}
            type="file"
            multiple
            accept=".md,.txt,.json,.yaml,.yml,.csv,.ts,.js,.go,.py,.rs,.svelte,.html,.sql"
            class="hidden"
            onchange={(e) => {
              const list = Array.from((e.currentTarget as HTMLInputElement).files ?? [])
              if (list.length > 0) {
                pickedFiles = list
                preview = null
              }
            }}
          />
          <button type="button" class="drop-box" onclick={() => filePickerEl?.click()}>
            {#if pickedFiles.length === 0}
              <strong>Click or drop Markdown, JSON, Notes, or Code files</strong>
              <span>Structural ~400-word chunking + SHA-256 provenance</span>
            {:else}
              <strong>{pickedFiles.length} file{pickedFiles.length === 1 ? '' : 's'} queued</strong>
              <span>{pickedFiles.map((f) => f.name).slice(0, 4).join(', ')}{pickedFiles.length > 4 ? '…' : ''}</span>
            {/if}
          </button>
        {:else if sub === 'source'}
          <label class="fld">
            <span>HTTPS URL or Local Vault / Folder Path</span>
            <input
              bind:value={sourceInput}
              placeholder="https://docs.example.com/guide  or  ~/Documents/notes"
              oninput={() => (preview = null)}
            />
          </label>
        {:else}
          <label class="fld">
            <span>Local Git Repository Directory</span>
            <div class="watch-row">
              <input bind:value={watchDir} placeholder=". or /path/to/repo" />
              <button type="button" class="pri-btn" disabled={busy} onclick={() => void runWatch(watchDir, false)}>
                {busy ? 'Indexing AST…' : 'Index & Watch'}
              </button>
            </div>
          </label>
          <div class="hint">Tree-sitter parses functions &amp; types into a private local-only <code>code-*</code> memory that auto-syncs on commits.</div>
          {#if watchedRepos.length > 0}
            <div class="wlist">
              {#each watchedRepos as wr}
                <div class="witem">
                  <button type="button" class="wjump" onclick={() => { onClose(); onOpenRepo(wr.shard) }}>
                    <code>#{wr.shard}</code>
                    <small>{wr.rootPath} · HEAD {(wr.headCommit || '').slice(0, 7)}</small>
                  </button>
                  <button type="button" class="unw-btn" disabled={busy} onclick={() => void runWatch(wr.rootPath, true)}>
                    Unwatch
                  </button>
                </div>
              {/each}
            </div>
          {/if}
        {/if}

        {#if sub !== 'watch'}
          <div class="opts-row">
            <input
              class="repo-in"
              bind:value={targetRepo}
              placeholder="Target #memory (optional — auto-slugged)"
            />
            <label class="chk">
              <input type="checkbox" bind:checked={scrubPrivate} />
              <span>Scrub PII &amp; block secrets</span>
            </label>
          </div>

          {#if preview}
            <div class="prev-box">
              <div class="prev-stats">
                <span><b>{preview.scannedFiles}</b> files</span>
                <span><b>{Math.max(1, Math.round(preview.totalBytes / 1024))}</b> KB</span>
                <span><b>{preview.createdFragments || preview.previews?.reduce((a, p) => a + (p.estimatedChunks || 1), 0) || 0}</b> chunks</span>
                {#if preview.redactedPii}
                  <span class="amber">{preview.redactedPii} PII redacted</span>
                {/if}
              </div>
              {#if preview.blockedFiles && preview.blockedFiles.length > 0}
                <div class="blocked-note">
                  🛡 Blocked {preview.blockedFiles.length} secret-bearing file(s): {preview.blockedFiles.map((b) => b.path).join(', ')}
                </div>
              {/if}
              {#if preview.truthNote}
                <div class="truth">{preview.truthNote}</div>
              {/if}
            </div>
          {/if}
        {/if}

        {#if errMsg}
          <div class="err">{errMsg}</div>
        {/if}
      </div>

      {#if sub !== 'watch'}
        <div class="mfoot">
          <button type="button" class="sec-btn" disabled={busy} onclick={() => void runIngest(true)}>
            {busy ? 'Scanning…' : 'Dry-run preview'}
          </button>
          <button type="button" class="pri-btn" disabled={busy} onclick={() => void runIngest(false)}>
            {busy ? 'Saving…' : 'Import to Memory'}
          </button>
        </div>
      {/if}
    </div>
  </div>
{/if}

<style>
  .hidden { display: none; }
  .overlay {
    position: fixed; inset: 0; z-index: 90;
    background: rgb(0 0 0 / 68%); backdrop-filter: blur(5px);
    display: grid; place-items: center; padding: 1rem;
  }
  .modal {
    width: min(560px, 100%); background: var(--surf); border: 1px solid var(--line2);
    border-radius: var(--radius-lg); box-shadow: 0 24px 64px rgb(0 0 0 / 75%); overflow: hidden;
  }
  .mhead {
    display: flex; justify-content: space-between; align-items: flex-start; gap: 1rem;
    padding: 1rem 1.15rem 0.75rem; border-bottom: 1px solid var(--line);
  }
  .mhead h3 { margin: 0; font-size: 15px; font-weight: 700; color: var(--ink); }
  .mhead p { margin: 0.2rem 0 0; font-size: 12.5px; color: var(--mut); }
  .xbtn {
    background: none; border: 0; color: var(--mut); font-size: 1.25rem; line-height: 1; cursor: pointer;
  }
  .tabs {
    display: flex; gap: 0.35rem; padding: 0.55rem 1.15rem;
    background: var(--bg); border-bottom: 1px solid var(--line);
  }
  .tabs button {
    background: transparent; border: 1px solid transparent; color: var(--mut);
    border-radius: 7px; padding: 0.25rem 0.7rem; font: inherit; font-size: 12.5px; font-weight: 500; cursor: pointer;
  }
  .tabs button.on {
    background: var(--surf2); border-color: var(--amber-line); color: var(--amber); font-weight: 600;
  }
  .mbody { padding: 1rem 1.15rem; display: grid; gap: 0.75rem; }
  .drop-box {
    border: 1.5px dashed var(--line2); border-radius: 10px; background: var(--bg);
    padding: 1.25rem 1rem; display: grid; gap: 0.25rem; text-align: center;
    color: var(--ink); font: inherit; cursor: pointer;
  }
  .drop-box:hover { border-color: var(--amber); }
  .drop-box strong { font-size: var(--text-body); }
  .drop-box span { font-size: 12.5px; color: var(--mut); }
  .fld { display: grid; gap: 0.35rem; font-size: 12.5px; color: var(--mut); font-weight: 500; }
  .fld input, .repo-in {
    background: var(--bg); border: 1px solid var(--line2); border-radius: 8px;
    color: var(--ink); padding: 0.5rem 0.7rem; font: inherit; font-size: var(--text-sm); outline: none;
  }
  .fld input:focus, .repo-in:focus { border-color: var(--amber); }
  .watch-row { display: flex; gap: 0.5rem; }
  .watch-row input { flex: 1; }
  .opts-row { display: flex; align-items: center; gap: 0.75rem; flex-wrap: wrap; }
  .repo-in { flex: 1; min-width: 190px; }
  .chk { display: inline-flex; align-items: center; gap: 0.38rem; font-size: var(--text-sm); color: var(--ink); cursor: pointer; }
  .hint { font-size: 12px; color: var(--mut); line-height: 1.45; }
  .hint code { color: var(--amber); font-family: 'JetBrains Mono', ui-monospace, monospace; }
  .wlist { display: grid; gap: 0.35rem; max-height: 160px; overflow-y: auto; }
  .witem {
    display: flex; align-items: center; justify-content: space-between; gap: 0.5rem;
    padding: 0.42rem 0.6rem; border: 1px solid var(--line); border-radius: 8px; background: var(--bg);
  }
  .wjump {
    background: none; border: 0; color: var(--ink); text-align: left; cursor: pointer;
    display: grid; gap: 0.1rem; font: inherit;
  }
  .wjump code { color: var(--ok); font-size: 12.5px; font-weight: 600; }
  .wjump small { color: var(--mut); font-size: 11.5px; }
  .unw-btn {
    background: none; border: 1px solid var(--line2); color: var(--mut);
    border-radius: 6px; padding: 0.2rem 0.5rem; font: inherit; font-size: 11.5px; cursor: pointer;
  }
  .prev-box {
    border: 1px solid var(--line2); background: var(--bg); border-radius: 9px;
    padding: 0.65rem 0.75rem; display: grid; gap: 0.38rem; font-size: 12.5px;
  }
  .prev-stats { display: flex; gap: 0.85rem; flex-wrap: wrap; color: var(--ink); }
  .prev-stats .amber { color: var(--amber); font-weight: 600; }
  .blocked-note { color: var(--bad); font-size: 12px; }
  .truth { font-size: 11.5px; color: var(--mut2); line-height: 1.35; }
  .err { color: var(--bad); font-size: var(--text-sm); }
  .mfoot {
    display: flex; justify-content: flex-end; gap: 0.55rem;
    padding: 0.75rem 1.15rem; border-top: 1px solid var(--line); background: var(--bg);
  }
  .sec-btn {
    background: transparent; border: 1px solid var(--line2); color: var(--ink2);
    border-radius: 8px; padding: 0.42rem 0.8rem; font: inherit; font-size: var(--text-sm); font-weight: 500; cursor: pointer;
  }
  .pri-btn {
    background: var(--amber); border: 0; color: #09090b;
    border-radius: 8px; padding: 0.42rem 0.9rem; font: inherit; font-size: var(--text-sm); font-weight: 600; cursor: pointer;
  }
  .pri-btn:disabled, .sec-btn:disabled { opacity: 0.45; cursor: default; }
</style>
