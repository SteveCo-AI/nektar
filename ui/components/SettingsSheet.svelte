<script lang="ts">
  import { onMount } from 'svelte'
  import type { HubCatalogEntry, PulseSignal, State } from '../lib/types'
  import { operatorFetch, switchNetworkProfile } from '../lib/api'
  import { fmtBytes, shortHash, shortHost } from '../lib/format'

  interface Props {
    s: State
    live: boolean
    pulse: PulseSignal | null
    marketEnabled: boolean
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { s, live, pulse, marketEnabled, onRefresh, onToast }: Props = $props()

  let confirmMain = $state(false)
  let switchBusy = $state(false)
  let switchMsg = $state('')
  let backingUp = $state(false)
  let hubs = $state<HubCatalogEntry[]>([])
  let addHubUrl = $state('')
  let hubBusy = $state('')
  let embedModel = $state('')
  let embedPct = $state(0)
  let embedActive = $state(false)
  let showDev = $state(false)
  let showRaw = $state(false)

  const isMain = $derived(s.network === 'main' || s.network === 'mainnet')

  async function loadExtras() {
    try {
      const er = await fetch('/v1/embeddings/status')
      if (er.ok) {
        const j = (await er.json()) as { active?: boolean; model?: string; coveragePct?: number }
        embedActive = Boolean(j.active)
        embedModel = j.model || ''
        embedPct = j.coveragePct ?? 0
      }
    } catch {}
    if (marketEnabled) {
      try {
        const hr = await fetch('/v1/hubs')
        if (hr.ok) {
          const j = (await hr.json()) as { hubs?: HubCatalogEntry[] }
          hubs = j.hubs ?? []
        }
      } catch {}
    }
  }

  onMount(() => {
    void loadExtras()
  })

  let lastSeq = 0
  $effect(() => {
    if (!pulse || pulse.seq === lastSeq) return
    lastSeq = pulse.seq
    if (pulse.event === 'host_joined' || pulse.event === 'host_left' || pulse.event === 'hub_joined' || pulse.event === 'hub_left') {
      void loadExtras()
    }
  })

  async function switchNet(target: 'main' | 'test') {
    if (target === 'main' && !confirmMain) {
      switchMsg = 'Check confirmation first'
      return
    }
    switchBusy = true
    switchMsg = ''
    try {
      const res = await switchNetworkProfile(target, target === 'main' ? 'I_UNDERSTAND' : undefined)
      if (!res || !res.ok) {
        switchMsg = res?.data?.error ?? 'Could not switch'
        return
      }
      if (res.data.daemonLive && res.data.url) {
        window.location.href = res.data.url
        return
      }
      switchMsg = `Switched profile (port ${res.data.port})`
    } finally {
      switchBusy = false
    }
  }

  async function runBackup() {
    backingUp = true
    try {
      const r = await operatorFetch('POST', '/v1/autonomy/backup', {}, 'Create encrypted backup')
      if (r && r.ok) {
        onToast('Backup created')
        await onRefresh()
      }
    } finally {
      backingUp = false
    }
  }

  async function joinHub(url: string) {
    const clean = url.trim()
    if (!clean || hubBusy) return
    hubBusy = clean
    try {
      const r = await operatorFetch('POST', '/v1/hubs', { url: clean }, `Connect ${shortHost(clean)}`)
      if (r && r.ok) {
        addHubUrl = ''
        onToast(`Connected ${shortHost(clean)}`)
        await Promise.all([loadExtras(), onRefresh()])
      }
    } finally {
      hubBusy = ''
    }
  }

  async function leaveHub(url: string) {
    if (hubBusy) return
    hubBusy = url
    try {
      const r = await operatorFetch('DELETE', `/v1/hubs?url=${encodeURIComponent(url)}`, undefined, `Disconnect ${shortHost(url)}`)
      if (r && r.ok) {
        onToast(`Disconnected ${shortHost(url)}`)
        await Promise.all([loadExtras(), onRefresh()])
      }
    } finally {
      hubBusy = ''
    }
  }
</script>

<div class="sheet-body">
  <div class="sec">
    <strong>Environment</strong>
    <p class="mut sm">
      Currently running on <strong>{isMain ? 'Live network (:18420)' : 'Sandbox network (:18430)'}</strong> · {live ? 'Connected' : 'Reconnecting'}
    </p>

    <div class="net-row">
      {#if isMain}
        <button type="button" class="btn-ghost" disabled={switchBusy} onclick={() => void switchNet('test')}>
          Switch to sandbox (:18430)
        </button>
      {:else}
        <label class="chk">
          <input type="checkbox" bind:checked={confirmMain} />
          <span class="sm">Confirm real funds</span>
        </label>
        <button type="button" class="btn-pri" disabled={switchBusy} onclick={() => void switchNet('main')}>
          Switch to live (:18420)
        </button>
      {/if}
    </div>
    {#if switchMsg}<span class="amber sm">{switchMsg}</span>{/if}
  </div>

  <div class="sec">
    <strong>Smart search</strong>
    <p class="mut sm">
      {#if embedActive}
        Using {embedModel} ({embedPct}% indexed).
      {:else}
        Full-text &amp; graph search active. Connect local Ollama for multilingual semantic recall.
      {/if}
    </p>
  </div>

  <div class="sec">
    <div class="row-hd">
      <strong>Encrypted backups</strong>
      {#if s.autonomy?.backup?.configured}
        <button type="button" class="btn-ghost" disabled={backingUp} onclick={() => void runBackup()}>
          {backingUp ? 'Backing up…' : 'Backup now'}
        </button>
      {/if}
    </div>
    <p class="mut sm">
      {#if s.autonomy?.backup?.configured}
        {s.autonomy.backup.totalBackups} snapshots{#if s.autonomy.backup.lastSizeBytes} · {fmtBytes(s.autonomy.backup.lastSizeBytes)}{/if}
      {:else}
        Set <code class="mono">NEKTAR_BACKUP_DIR</code> to enable automatic encrypted backups.
      {/if}
    </p>
  </div>

  {#if marketEnabled}
    <div class="sec">
      <strong>Discovery hubs ({hubs.filter((h) => h.connected).length})</strong>
      <form
        class="inline-row"
        onsubmit={(e) => {
          e.preventDefault()
          void joinHub(addHubUrl)
        }}
      >
        <input type="url" class="in" bind:value={addHubUrl} placeholder="https://overlay.example.com" />
        <button type="submit" class="btn-ghost" disabled={!addHubUrl.trim() || Boolean(hubBusy)}>Add</button>
      </form>
      {#if hubs.length > 0}
        <div class="hub-list">
          {#each hubs as h (h.url)}
            <div class="hub-row">
              <span>{shortHost(h.url)}</span>
              {#if h.connected}
                <button type="button" class="link-mut" disabled={hubBusy === h.url} onclick={() => void leaveHub(h.url)}>Disconnect</button>
              {:else}
                <button type="button" class="link-acc" disabled={hubBusy === h.url || !h.reachable} onclick={() => void joinHub(h.url)}>Connect</button>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </div>
  {/if}

  <div class="sec">
    <button type="button" class="fold-btn" onclick={() => (showDev = !showDev)}>
      {showDev ? 'Hide developer details ▾' : 'Developer details ▸'}
    </button>
    {#if showDev}
      <dl class="tech-kv mono">
        <dt>Identity</dt><dd>{shortHash(s.pub, 14, 10)}</dd>
        <dt>Metrics</dt><dd><a class="link-acc" href="/v1/metrics" target="_blank" rel="noreferrer">/v1/metrics ↗</a></dd>
      </dl>
      <button type="button" class="fold-btn" onclick={() => (showRaw = !showRaw)}>
        {showRaw ? 'Hide raw JSON ▾' : 'Inspect raw node state JSON ▸'}
      </button>
      {#if showRaw}
        <pre class="raw mono">{JSON.stringify(s, null, 2)}</pre>
      {/if}
    {/if}
  </div>
</div>

<style>
  .sheet-body {
    display: flex;
    flex-direction: column;
    gap: 1.1rem;
  }
  .sec {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding-bottom: 0.9rem;
    border-bottom: 1px solid var(--line);
  }
  .sec:last-child {
    border-bottom: 0;
  }
  .sec p {
    margin: 0;
  }
  .row-hd,
  .net-row,
  .inline-row,
  .hub-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .chk {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    color: var(--ink2);
    cursor: pointer;
  }
  .chk input {
    accent-color: var(--amber);
    margin: 0;
  }
  .in {
    flex: 1;
    min-width: 150px;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.4rem 0.65rem;
    font-size: var(--text-sm);
  }
  .hub-list {
    display: flex;
    flex-direction: column;
  }
  .hub-row {
    padding: 0.42rem 0;
    border-top: 1px solid var(--line);
    font-size: var(--text-sm);
  }
  .btn-pri {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.38rem 0.8rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.36rem 0.75rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .link-acc,
  .link-mut,
  .fold-btn {
    background: none;
    border: 0;
    padding: 0;
    font-size: var(--text-sm);
    cursor: pointer;
    text-decoration: none;
    text-align: left;
  }
  .link-acc {
    color: var(--amber);
  }
  .link-mut,
  .fold-btn {
    color: var(--mut);
  }
  .tech-kv {
    margin: 0;
    display: grid;
    grid-template-columns: 76px minmax(0, 1fr);
    gap: 0.25rem 0.6rem;
    font-size: var(--text-sm);
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
  }
  .raw {
    margin: 0;
    padding: 0.65rem;
    max-height: 260px;
    overflow: auto;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 12px;
    color: var(--ink2);
  }
  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
  }
  .amber {
    color: var(--amber);
  }
</style>
