<script lang="ts">
  import type { RepoSummary, WatchedRepoInfo } from '../lib/types'
  import { postJSON } from '../lib/api'
  import { prettyTopic, type HiveTopic, type VaultRow } from './AgentsModel'

  interface Props {
    rows: VaultRow[]
    selectedTopic: string
    activeTopicMeta: HiveTopic | null
    activeRepoSummary: RepoSummary | null
    firstRepoName: string | null
    repos?: RepoSummary[]
    watchedRepos?: WatchedRepoInfo[]
    treasuryFunded: boolean
    onClearTopic: () => void
    onToggleListing: (shard: string, active: boolean) => void
    onInspectRepo: (repo: string, branch?: string) => void
    onOpenIngest: () => void
    onOpenRow: (row: VaultRow) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    rows,
    selectedTopic,
    activeTopicMeta,
    activeRepoSummary,
    firstRepoName,
    repos = [],
    watchedRepos = [],
    treasuryFunded,
    onClearTopic,
    onToggleListing,
    onInspectRepo,
    onOpenIngest,
    onOpenRow,
    onRefresh,
    onToast
  }: Props = $props()

  let noteText = $state('')
  let busy = $state(false)

  const forkAlerts = $derived.by(() => {
    const out: Array<{ repo: string; branch: string }> = []
    for (const r of repos) {
      const fb = (r.branches ?? []).find((b) => b.startsWith('fork/'))
      if (fb) out.push({ repo: r.repo, branch: fb })
    }
    return out
  })

  async function saveMemory() {
    const body = noteText.trim()
    if (!body || busy) return
    busy = true
    try {
      let targetShard = selectedTopic !== '__all__' ? selectedTopic : 'notes'
      if (selectedTopic === '__all__') {
        try {
          const cl = await fetch(`/v1/topics/cluster?hint=${encodeURIComponent(body.slice(0, 180))}`)
          if (cl.ok) {
            const j = (await cl.json()) as { cluster?: string }
            if (j.cluster && j.cluster !== 'general') targetShard = j.cluster
          }
        } catch {}
      }
      const res = await postJSON<{ anchorTxid?: string }>('/v1/remember', {
        shard: targetShard,
        text: body,
        autoAnchor: treasuryFunded
      })
      if (!res.ok) {
        onToast(res.data.error ?? `Save failed (${res.status})`, true)
        return
      }
      noteText = ''
      onToast(
        res.data.anchorTxid
          ? `Saved & anchored to #${targetShard} ✓`
          : `Saved to #${targetShard} ✓`
      )
      await onRefresh()
    } catch (e) {
      onToast(String(e), true)
    } finally {
      busy = false
    }
  }
</script>

<section class="vault">
  <!-- Unified Twetch-Style Brain Composer -->
  <div class="brain-comp">
    <input
      bind:value={noteText}
      placeholder={selectedTopic !== '__all__'
        ? `Remember something in #${selectedTopic}…`
        : 'Remember a fact, rule, or drop any file / .nkt…'}
      disabled={busy}
      onkeydown={(e) => {
        if (e.key === 'Enter' && !e.shiftKey) {
          e.preventDefault()
          void saveMemory()
        }
      }}
    />
    <div class="comp-acts">
      <button type="button" class="ghost-act" onclick={onOpenIngest} title="Ingest files, URL, folder, or watch Git repo">
        + Files / Repo
      </button>
      {#if selectedTopic !== '__all__' || firstRepoName}
        <button
          type="button"
          class="ghost-act"
          onclick={() => {
            const target = selectedTopic !== '__all__' ? selectedTopic : firstRepoName
            if (target) onInspectRepo(target)
          }}
          title="Inspect Git commit history, blame, and .nkt export"
        >
          History
        </button>
      {/if}
      <button type="button" class="save-btn" onclick={() => void saveMemory()} disabled={busy || !noteText.trim()}>
        {busy ? '…' : 'Remember'}
      </button>
    </div>
  </div>

  <!-- Only surfaces when filtering a topic, resolving a conflict fork, or watching a codebase -->
  {#if activeTopicMeta || forkAlerts.length > 0 || watchedRepos.length > 0}
    <div class="ctx-bar">
      {#if activeTopicMeta}
        <button type="button" class="filter-chip" onclick={onClearTopic} title="Clear memory filter">
          #{activeTopicMeta.shard} <span>×</span>
        </button>
        {#if activeTopicMeta.listed}
          <button
            type="button"
            class="ctx-btn"
            onclick={() => onToggleListing(activeTopicMeta.shard, !activeTopicMeta.active)}
          >
            {activeTopicMeta.active ? 'Pause selling' : 'Resume selling'}
          </button>
        {/if}
        {#if activeRepoSummary}
          <button type="button" class="ctx-btn" onclick={() => onInspectRepo(activeRepoSummary.repo)}>
            {activeRepoSummary.commitCount} commits →
          </button>
        {/if}
      {/if}
      {#each forkAlerts as fa}
        <button type="button" class="fork-pill" onclick={() => onInspectRepo(fa.repo, fa.branch)}>
          ⚡ Resolve #{fa.repo} ({fa.branch})
        </button>
      {/each}
      {#each watchedRepos.slice(0, 2) as wr}
        <button type="button" class="watch-pill" onclick={() => onInspectRepo(wr.shard)} title={wr.rootPath}>
          Watching #{wr.shard}
        </button>
      {/each}
    </div>
  {/if}

  {#if rows.length === 0}
    <div class="empty">Nothing saved yet — type a fact above or connect an AI app.</div>
  {:else}
    <div class="list">
      {#each rows as row (row.id)}
        <button type="button" class="row" onclick={() => onOpenRow(row)}>
          <span class="rdot" class:ok={row.dot === 'ok'} class:warn={row.dot === 'warn'} class:bad={row.dot === 'bad'}></span>
          <span class="rtxt">{row.text}</span>
          <span class="rmeta">
            {#if row.sats}
              <b class="rsats" class:ok={row.satsTone === 'ok'} class:amber={row.satsTone === 'amber'}>{row.sats}</b>
            {/if}
            <span class="rtopic">{row.topic}</span>
            <span class="rtime">{row.time}</span>
          </span>
        </button>
      {/each}
    </div>
  {/if}
</section>

<style>
  .vault {
    display: flex;
    flex-direction: column;
    flex: 1;
    background: #000000;
  }
  .brain-comp {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    padding: 0.78rem 1.25rem;
    border-bottom: 1px solid var(--line);
    background: #000000;
  }
  .brain-comp input {
    flex: 1;
    min-width: 0;
    background: transparent;
    border: 0;
    color: #ffffff;
    font: inherit;
    font-size: 0.94rem;
    outline: none;
  }
  .brain-comp input::placeholder { color: var(--mut2); }
  .comp-acts {
    display: flex;
    align-items: center;
    gap: 0.42rem;
    flex-shrink: 0;
  }
  .ghost-act {
    background: none;
    border: 1px solid var(--line);
    border-radius: 999px;
    color: var(--mut);
    padding: 0.3rem 0.72rem;
    font: inherit;
    font-size: 0.75rem;
    font-weight: 700;
    cursor: pointer;
    transition: border-color 0.14s, color 0.14s;
  }
  .ghost-act:hover { border-color: var(--line2); color: #ffffff; }
  .save-btn {
    background: var(--amber);
    color: #000000;
    border: 0;
    border-radius: 999px;
    padding: 0.34rem 0.92rem;
    font: inherit;
    font-size: 0.78rem;
    font-weight: 800;
    cursor: pointer;
  }
  .save-btn:disabled { opacity: 0.34; cursor: default; }

  .ctx-bar {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
    padding: 0.5rem 1.25rem;
    background: var(--surf);
    border-bottom: 1px solid var(--line);
  }
  .filter-chip {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    background: rgb(247 153 27 / 12%);
    color: var(--amber);
    border: 1px solid rgb(247 153 27 / 32%);
    border-radius: 999px;
    padding: 0.16rem 0.6rem;
    font: inherit;
    font-size: 0.74rem;
    font-weight: 700;
    cursor: pointer;
  }
  .ctx-btn {
    background: none;
    border: 1px solid var(--line);
    border-radius: 999px;
    color: var(--mut);
    padding: 0.16rem 0.6rem;
    font: inherit;
    font-size: 0.72rem;
    font-weight: 600;
    cursor: pointer;
  }
  .ctx-btn:hover { border-color: var(--line2); color: #ffffff; }
  .watch-pill {
    background: rgb(46 229 141 / 10%);
    border: 1px solid rgb(46 229 141 / 30%);
    color: var(--ok);
    border-radius: 999px;
    padding: 0.16rem 0.58rem;
    font: 700 0.72rem system-ui, sans-serif;
    cursor: pointer;
  }
  .fork-pill {
    background: rgb(247 153 27 / 14%);
    border: 1px solid rgb(247 153 27 / 42%);
    color: var(--amber);
    border-radius: 999px;
    padding: 0.16rem 0.6rem;
    font: 700 0.72rem system-ui, sans-serif;
    cursor: pointer;
  }

  .list { display: flex; flex-direction: column; }
  .row {
    width: 100%;
    display: flex;
    align-items: center;
    gap: 0.78rem;
    padding: 0.85rem 1.25rem;
    background: #000000;
    border: 0;
    border-bottom: 1px solid var(--line);
    color: #ffffff;
    font: inherit;
    text-align: left;
    cursor: pointer;
    transition: background 0.12s;
  }
  .row:hover { background: var(--surf); }
  .rdot {
    width: 6.5px;
    height: 6.5px;
    border-radius: 50%;
    background: var(--mut2);
    flex-shrink: 0;
  }
  .rdot.ok { background: var(--ok); }
  .rdot.warn { background: var(--amber); }
  .rdot.bad { background: var(--bad); }
  .rtxt {
    flex: 1;
    min-width: 0;
    font-size: 0.9rem;
    color: #f4f4f5;
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .rmeta {
    display: flex;
    align-items: center;
    gap: 0.65rem;
    flex-shrink: 0;
  }
  .rsats {
    font-family: ui-monospace, monospace;
    font-size: 0.78rem;
    font-weight: 800;
    font-variant-numeric: tabular-nums;
  }
  .rsats.ok { color: var(--ok); }
  .rsats.amber { color: var(--amber); }
  .rtopic {
    font-size: 0.76rem;
    font-weight: 600;
    color: var(--mut);
  }
  .rtime {
    font-family: ui-monospace, monospace;
    font-size: 0.72rem;
    color: var(--mut2);
    font-variant-numeric: tabular-nums;
    min-width: 26px;
    text-align: right;
  }
  .empty {
    padding: 3.2rem 1.25rem;
    text-align: center;
    color: var(--mut2);
    font-size: 0.86rem;
  }
</style>
