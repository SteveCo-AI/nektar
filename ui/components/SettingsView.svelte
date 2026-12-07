<script lang="ts">
  import { onMount } from 'svelte'
  import type { HubCatalogEntry, PulseSignal, State } from '../lib/types'
  import { operatorFetch, switchNetworkProfile } from '../lib/api'
  import { fmtBytes, isInternalTopicId, shortHash, shortHost } from '../lib/format'
  import TelemetryPanel from './TelemetryPanel.svelte'

  interface Props {
    s: State
    live: boolean
    pulse: PulseSignal | null
    sub?: 'general' | 'embeddings' | 'hubs'
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { s, live, pulse, sub = $bindable<'general' | 'embeddings' | 'hubs'>('general'), onRefresh, onToast }: Props = $props()

  let hubs = $state<HubCatalogEntry[]>([])
  let loadingHubs = $state(false)
  let addUrl = $state('')
  let busyHub = $state('')
  let showDevDiag = $state(false)
  let showRawState = $state(false)
  let backingUp = $state(false)

  // Network switchboard inline controls
  let confirmMain = $state(false)
  let switchBusy = $state(false)
  let switchMsg = $state('')
  const isMain = $derived(s.network === 'main' || s.network === 'mainnet')

  interface DetectedEngine {
    provider: string
    baseUrl: string
    models?: string[]
    bestModel?: string
  }
  interface EmbedStatus {
    configuredProvider?: string
    active?: boolean
    mode?: string
    provider?: string
    model?: string
    modelId?: string
    baseUrl?: string
    dims?: number
    isLocal?: boolean
    privateSafe?: boolean
    allowRemotePrivate?: boolean
    circuitState?: string
    lastError?: string
    embeddedFragments?: number
    eligibleFragments?: number
    privateFragments?: number
    coveragePct?: number
    detectedEngines?: DetectedEngine[]
    backfill?: { running?: boolean; indexedCount?: number }
  }
  let embedStatus = $state<EmbedStatus | null>(null)
  let loadingEmbed = $state(false)
  let savingEmbed = $state(false)
  let pullingModel = $state('')
  let reindexingEmbed = $state(false)
  let showEmbedForm = $state(false)
  let embedProvider = $state('auto')
  let embedModel = $state('')
  let embedBaseURL = $state('')
  let embedAPIKey = $state('')
  let embedAllowRemotePrivate = $state(false)

  async function doSwitchNetwork(target: 'main' | 'test') {
    if (target === 'main' && !confirmMain) {
      switchMsg = 'Check I_UNDERSTAND first'
      return
    }
    switchBusy = true
    switchMsg = ''
    const res = await switchNetworkProfile(target, target === 'main' ? 'I_UNDERSTAND' : undefined)
    switchBusy = false
    if (!res || !res.ok) {
      switchMsg = res?.data?.error ?? 'Switch cancelled'
      return
    }
    if (res.data.daemonLive && res.data.url) {
      window.location.href = res.data.url
      return
    }
    switchMsg = `Switched profile to ${res.data.network.toUpperCase()} (:${res.data.port}).`
  }

  async function loadEmbedStatus(probe = false) {
    loadingEmbed = true
    try {
      const r = await fetch(`/v1/embeddings/status${probe ? '?probe=1' : ''}`)
      if (r.ok) {
        const j = (await r.json()) as EmbedStatus
        embedStatus = j
        if (!showEmbedForm) {
          embedProvider = j.configuredProvider || 'auto'
          embedModel = j.model || ''
          embedBaseURL = j.baseUrl || ''
          embedAllowRemotePrivate = Boolean(j.allowRemotePrivate)
        }
      }
    } catch {
    } finally {
      loadingEmbed = false
    }
  }

  async function saveEmbedConfig() {
    savingEmbed = true
    try {
      const payload: Record<string, unknown> = {
        provider: embedProvider,
        model: embedModel.trim(),
        baseUrl: embedBaseURL.trim(),
        allowRemotePrivate: embedAllowRemotePrivate
      }
      if (embedAPIKey.trim()) payload.apiKey = embedAPIKey.trim()
      const r = await operatorFetch('POST', '/v1/embeddings/config', payload, 'Update semantic embedding provider')
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Failed to save embedding config', true)
      } else {
        embedStatus = (await r.json()) as EmbedStatus
        embedAPIKey = ''
        showEmbedForm = false
        onToast('Semantic embedding provider updated (background backfill started)')
      }
    } finally {
      savingEmbed = false
    }
  }

  async function pullOllamaEmbed(model: string, baseUrl?: string) {
    pullingModel = model
    try {
      const r = await operatorFetch('POST', '/v1/embeddings/pull', { model, baseUrl: baseUrl || '' }, `Pull ${model} into local Ollama`)
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? `Failed to pull ${model}`, true)
      } else {
        embedStatus = (await r.json()) as EmbedStatus
        onToast(`Enabled ${model} via local Ollama (backfill started)`)
      }
    } finally {
      pullingModel = ''
    }
  }

  async function triggerEmbedReindex() {
    reindexingEmbed = true
    try {
      const r = await operatorFetch('POST', '/v1/embeddings/reindex', { wait: false, prune: false }, 'Reindex memory embeddings')
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Reindex failed', true)
      } else {
        onToast('Background semantic reindex started')
        await loadEmbedStatus(false)
      }
    } finally {
      reindexingEmbed = false
    }
  }

  const ollamaEngine = $derived(embedStatus?.detectedEngines?.find((e) => e.provider === 'ollama') ?? null)

  async function loadHubs(force = false) {
    loadingHubs = true
    try {
      const r = await fetch(`/v1/hubs${force ? '?refresh=1' : ''}`)
      if (r.ok) {
        const j = (await r.json()) as { hubs?: HubCatalogEntry[] }
        hubs = j.hubs ?? []
      }
    } catch {
    } finally {
      loadingHubs = false
    }
  }

  onMount(() => {
    if (s.marketEnabled) void loadHubs()
    void loadEmbedStatus(true)
  })

  let lastPulseSeq = 0
  $effect(() => {
    if (!pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    if (sub === 'hubs' && (pulse.event === 'hub_joined' || pulse.event === 'hub_left' || pulse.event === 'hosts_updated')) {
      void loadHubs()
    }
    if (sub === 'embeddings' && pulse.event === 'embed_updated') {
      void loadEmbedStatus(false)
    }
  })

  function formatHubFee(h: HubCatalogEntry): string {
    if (h.feePreset === 'free' || !h.fees?.prices || Object.keys(h.fees.prices).length === 0) return 'Free'
    const vals = Object.values(h.fees.prices).filter((v) => Number.isFinite(v) && v > 0)
    if (!vals.length) return 'Free'
    const minFee = Math.min(...vals)
    const maxFee = Math.max(...vals)
    return minFee === maxFee ? `${minFee} sats` : `${minFee}-${maxFee} sats`
  }

  function cleanTopics(h: HubCatalogEntry): string[] {
    return (h.topics ?? []).filter((t) => !isInternalTopicId(t)).slice(0, 4)
  }

  async function joinHub(url: string) {
    const clean = url.trim()
    if (!clean || busyHub) return
    busyHub = clean
    try {
      const r = await operatorFetch('POST', '/v1/hubs', { url: clean }, `Connect to ${shortHost(clean)}`)
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? `Failed to join ${shortHost(clean)}`, true)
      } else {
        addUrl = ''
        onToast(`Connected to ${shortHost(clean)}`)
        await Promise.all([loadHubs(true), onRefresh()])
      }
    } finally {
      busyHub = ''
    }
  }

  async function leaveHub(url: string) {
    if (busyHub) return
    busyHub = url
    try {
      const r = await operatorFetch('DELETE', `/v1/hubs?url=${encodeURIComponent(url)}`, undefined, `Disconnect ${shortHost(url)}`)
      if (!r) return
      if (!r.ok) onToast(`Could not disconnect ${shortHost(url)}`, true)
      else {
        onToast(`Disconnected ${shortHost(url)}`)
        await Promise.all([loadHubs(true), onRefresh()])
      }
    } finally {
      busyHub = ''
    }
  }

  async function runBackup() {
    backingUp = true
    try {
      const r = await operatorFetch('POST', '/v1/autonomy/backup', {}, 'Create encrypted WAL backup')
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Backup failed', true)
      } else {
        onToast('Encrypted backup completed')
        await onRefresh()
      }
    } finally {
      backingUp = false
    }
  }

  async function copyCmd(cmd: string) {
    await navigator.clipboard.writeText(cmd).catch(() => {})
    onToast('Command copied')
  }

  const selfHostCmd = $derived(
    isMain
      ? 'nektar hub up --domain overlay.example.com --mainnet --confirm I_UNDERSTAND'
      : 'nektar hub up --domain overlay.example.com'
  )
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>Settings</h1>
      <p class="sub">
        {s.marketEnabled
          ? 'Network profile, local semantic recall, encrypted backups, and discovery Hubs.'
          : 'Network profile, local semantic recall, encrypted backups, and diagnostics.'}
      </p>
    </div>
    <div class="seg" role="tablist">
      <button type="button" role="tab" aria-selected={sub === 'general'} class:on={sub === 'general'} onclick={() => (sub = 'general')}>General</button>
      <button type="button" role="tab" aria-selected={sub === 'embeddings'} class:on={sub === 'embeddings'} onclick={() => (sub = 'embeddings')}>Semantic Recall</button>
      <button type="button" role="tab" aria-selected={sub === 'hubs'} class:on={sub === 'hubs'} onclick={() => (sub = 'hubs')}>
        {s.marketEnabled ? 'Hubs & Diagnostics' : 'Diagnostics'}
      </button>
    </div>
  </header>

  {#if sub === 'general'}
    <section class="card-block">
      <h2>Node &amp; Network Switchboard</h2>
      <dl class="kv">
        <dt>Network</dt>
        <dd>{isMain ? 'BSV Mainnet (:18420)' : s.network === 'testnet' ? 'BSV Testnet (:18430)' : s.network}</dd>
        <dt>Live stream</dt>
        <dd class:ok={live} class:bad={!live}>{live ? 'Connected (SSE push active)' : 'Reconnecting…'}</dd>
        <dt>Custody</dt>
        <dd>{s.treasury.walletMode === 'client' ? 'BSV Desktop (:3321)' : 'Embedded local SQLite wallet'}</dd>
        <dt>Identity</dt>
        <dd class="mono">{shortHash(s.pub, 14, 10)}</dd>
        {#if s.marketEnabled}
          <dt>Connected Hubs</dt>
          <dd class="num">{s.net.hosts?.length ?? 0} active <button type="button" class="inline-link" onclick={() => (sub = 'hubs')}>Manage →</button></dd>
        {/if}
        {#if s.hub?.overlayOrigin}
          <dt>Embedded Hub</dt>
          <dd class="mono">{s.hub.overlayOrigin}</dd>
        {/if}
      </dl>

      <div class="net-switch">
        {#if isMain}
          <button type="button" class="btn-sec sm" disabled={switchBusy} onclick={() => doSwitchNetwork('test')}>
            Switch to Testnet (:18430)
          </button>
        {:else}
          <label class="chk-row sm-txt">
            <input type="checkbox" bind:checked={confirmMain} />
            <span class="mono">I_UNDERSTAND (real BSV)</span>
          </label>
          <button type="button" class="btn-pri sm" disabled={switchBusy} onclick={() => doSwitchNetwork('main')}>
            Switch to Mainnet (:18420)
          </button>
        {/if}
        {#if switchMsg}<span class="amber sm-txt">{switchMsg}</span>{/if}
      </div>
    </section>

    <section class="card-block">
      <div class="block-head">
        <div>
          <h2>Encrypted backups</h2>
          <p class="mut sm-txt">
            {#if s.autonomy?.backup?.configured}
              Target: {s.autonomy.backup.target || 'configured'} · {s.autonomy.backup.totalBackups} snapshots
              {#if s.autonomy.backup.lastSizeBytes} ({fmtBytes(s.autonomy.backup.lastSizeBytes)}){/if}
            {:else}
              Set <code class="mono">NEKTAR_BACKUP_DIR</code> or <code class="mono">NEKTAR_BACKUP_BSTORE_URL</code> for automatic encrypted WAL backups.
            {/if}
          </p>
        </div>
        {#if s.autonomy?.backup?.configured}
          <button type="button" class="btn-sec sm" disabled={backingUp} onclick={runBackup}>
            {backingUp ? 'Backing up…' : 'Backup now'}
          </button>
        {/if}
      </div>
    </section>

    <section class="card-block">
      <div class="block-head">
        <div>
          <h2>CLI &amp; MCP Reference</h2>
          <p class="mut sm-txt">
            Run <code class="mono">nektar --help</code> in your terminal or browse the full command &amp; protocol docs.
          </p>
        </div>
        <a class="btn-sec sm link-a" href="https://nektar.run/docs/" target="_blank" rel="noreferrer">Open Docs ↗</a>
      </div>
    </section>

    <section class="card-block">
      <h2>Honest boundaries</h2>
      <p class="mut sm-txt">
        Nektar receipts prove that a cited record was saved, remained unaltered, and was derivable by its anchor time.
        They never prove that a claim is objectively true, and model identities are declared rather than zkML-proven.
      </p>
    </section>
  {:else if sub === 'embeddings'}
    <section class="card-block">
      <div class="block-head">
        <div>
          <h2>Semantic Recall (Neural Embeddings)</h2>
          <p class="mut sm-txt">
            {#if embedStatus?.active}
              <span class:ok={embedStatus.privateSafe} class:amber={!embedStatus.privateSafe}>
                {embedStatus.model} ({embedStatus.provider}) · {embedStatus.privateSafe ? 'Local Private-Safe (AES-GCM)' : embedStatus.allowRemotePrivate ? 'Remote + Private Opt-In' : 'Remote Public-Only'}
              </span>
              {#if embedStatus.dims} · {embedStatus.dims}d{/if}
            {:else}
              BM25 + Knowledge Graph active. Connect local Ollama (<code class="mono">bge-m3</code> / <code class="mono">nomic-embed-text</code>) or a cloud provider for multilingual semantic recall.
            {/if}
          </p>
        </div>
        <div class="btn-row">
          {#if embedStatus?.active}
            <button type="button" class="btn-sec sm" disabled={reindexingEmbed} onclick={() => void triggerEmbedReindex()}>
              {reindexingEmbed ? 'Reindexing…' : 'Reindex'}
            </button>
          {/if}
          <button type="button" class="btn-sec sm" onclick={() => (showEmbedForm = !showEmbedForm)}>
            {showEmbedForm ? 'Close' : 'Configure'}
          </button>
        </div>
      </div>

      {#if embedStatus}
        <div class="embed-cov">
          <div class="cov-meta sm-txt">
            <span>
              Coverage: <strong>{embedStatus.embeddedFragments ?? 0} / {embedStatus.eligibleFragments ?? 0}</strong> ({embedStatus.coveragePct ?? 0}%)
              {#if embedStatus.backfill?.running} · backfilling…{/if}
            </span>
            {#if embedStatus.circuitState === 'open'}
              <span class="bad">Circuit open (degraded to BM25)</span>
            {/if}
          </div>
          <div class="cov-bar"><div class="cov-fill" style:width="{Math.min(100, embedStatus.coveragePct ?? 0)}%"></div></div>
        </div>

        {#if ollamaEngine && (!embedStatus.active || embedStatus.provider !== 'ollama')}
          <div class="btn-row">
            <button type="button" class="btn-pri sm" disabled={Boolean(pullingModel)} onclick={() => void pullOllamaEmbed('bge-m3', ollamaEngine.baseUrl)}>
              {pullingModel === 'bge-m3' ? 'Pulling bge-m3…' : 'Enable bge-m3 (DE+EN+Code · Ollama)'}
            </button>
            <button type="button" class="btn-sec sm" disabled={Boolean(pullingModel)} onclick={() => void pullOllamaEmbed('nomic-embed-text', ollamaEngine.baseUrl)}>
              {pullingModel === 'nomic-embed-text' ? 'Pulling nomic…' : 'Enable nomic-embed-text (Fast)'}
            </button>
          </div>
        {/if}
      {/if}

      {#if showEmbedForm}
        <form class="embed-form" onsubmit={(e) => { e.preventDefault(); void saveEmbedConfig() }}>
          <div class="embed-grid">
            <label class="field">
              <span>Provider</span>
              <select class="in" bind:value={embedProvider}>
                <option value="auto">Auto-detect local (Ollama / LM Studio / llama.cpp)</option>
                <option value="ollama">Ollama (local)</option>
                <option value="lmstudio">LM Studio (local)</option>
                <option value="llamacpp">llama.cpp server (local)</option>
                <option value="openai">OpenAI (text-embedding-3-small)</option>
                <option value="gemini">Google Gemini (text-embedding-004)</option>
                <option value="voyage">Voyage AI</option>
                <option value="jina">Jina Embeddings v3</option>
                <option value="custom">Custom OpenAI-compatible URL</option>
                <option value="hash">HashEmbedder (pure-Go fallback)</option>
                <option value="disabled">Disabled (BM25 + Graph only)</option>
              </select>
            </label>
            <label class="field">
              <span>Model (optional)</span>
              <input type="text" class="in" bind:value={embedModel} placeholder="bge-m3" />
            </label>
            <label class="field">
              <span>Base URL (optional)</span>
              <input type="text" class="in" bind:value={embedBaseURL} placeholder="http://127.0.0.1:11434" />
            </label>
            <label class="field">
              <span>API Key (remote only)</span>
              <input type="password" class="in" bind:value={embedAPIKey} placeholder="Leave blank for local or env key" />
            </label>
          </div>
          {#if !['auto', 'ollama', 'lmstudio', 'llamacpp', 'hash', 'disabled'].includes(embedProvider)}
            <label class="chk-row sm-txt mut">
              <input type="checkbox" bind:checked={embedAllowRemotePrivate} />
              Allow sending private memories to this remote cloud API (off by default for privacy)
            </label>
          {/if}
          <div class="btn-row">
            <button type="submit" class="btn-pri sm" disabled={savingEmbed}>{savingEmbed ? 'Saving…' : 'Save & Activate'}</button>
            <button type="button" class="btn-sec sm" disabled={loadingEmbed} onclick={() => void loadEmbedStatus(true)}>Re-probe Local Engines</button>
          </div>
        </form>
      {/if}
    </section>
  {:else}
    {#if s.marketEnabled}
    <section class="card-block">
      <div class="block-head">
        <div>
          <h2>Connected Discovery Hubs</h2>
          <p class="mut sm-txt">Your node connects to public relay Hubs automatically. Add or remove Hub origins anytime.</p>
        </div>
        <button type="button" class="btn-sec sm" disabled={loadingHubs} onclick={() => void loadHubs(true)}>
          {loadingHubs ? 'Refreshing…' : 'Refresh'}
        </button>
      </div>

      <form class="add-row" onsubmit={(e) => { e.preventDefault(); void joinHub(addUrl) }}>
        <input type="url" class="in" bind:value={addUrl} placeholder="https://overlay.example.com" />
        <button type="submit" class="btn-pri sm" disabled={!addUrl.trim() || Boolean(busyHub)}>Add Hub</button>
      </form>

      {#if hubs.length === 0 && !loadingHubs}
        <p class="mut sm-txt">No Hubs discovered yet. Add a Hub origin URL above.</p>
      {:else}
        <div class="tbl-wrap">
          <table class="tbl">
            <thead>
              <tr>
                <th>Hub</th>
                <th>Status</th>
                <th>Fees</th>
                <th>Latency</th>
                <th></th>
              </tr>
            </thead>
            <tbody>
              {#each hubs as h (h.url)}
                <tr>
                  <td>
                    <div class="h-name">{shortHost(h.url)}</div>
                    {#if cleanTopics(h).length > 0}
                      <div class="h-sub">{cleanTopics(h).join(' · ')}</div>
                    {/if}
                  </td>
                  <td>
                    <span class="st" class:ok={h.reachable && h.connected} class:amber={h.reachable && !h.connected} class:bad={!h.reachable}>
                      {!h.reachable ? 'Offline' : h.connected ? 'Connected' : 'Available'}
                    </span>
                    {#if h.replicas && h.replicas > 1}
                      <span class="mut sm-txt"> · {h.replicas} replicas</span>
                    {/if}
                  </td>
                  <td class="num">{formatHubFee(h)}</td>
                  <td class="num mut">{h.reachable && h.latencyMs > 0 ? `${h.latencyMs}ms` : 'n/a'}</td>
                  <td class="tr">
                    {#if h.connected}
                      <button type="button" class="row-btn" disabled={busyHub === h.url} onclick={() => void leaveHub(h.url)}>Disconnect</button>
                    {:else}
                      <button type="button" class="row-btn pri" disabled={busyHub === h.url || !h.reachable} onclick={() => void joinHub(h.url)}>Connect</button>
                    {/if}
                  </td>
                </tr>
              {/each}
            </tbody>
          </table>
        </div>
      {/if}
    </section>

    <section class="card-block">
      <h2>Optional: Self-host a bare-origin Hub</h2>
      <p class="mut sm-txt">For operators running public or private relay infrastructure. Native Go with automatic TLS and peer sync in one command.</p>
      <div class="cmd-box">
        <code class="mono">{selfHostCmd}</code>
        <button type="button" class="btn-sec sm" onclick={() => void copyCmd(selfHostCmd)}>Copy</button>
      </div>
    </section>
    {/if}

    <!-- Collapsed Developer Diagnostics Accordion (Telemetry + Raw State JSON) -->
    <section class="card-block">
      <button type="button" class="acc-head" onclick={() => (showDevDiag = !showDevDiag)}>
        <div>
          <h2>Developer Diagnostics</h2>
          <p class="mut sm-txt">
            {s.marketEnabled
              ? 'Live Prometheus OpenMetrics (/v1/metrics), remote Hub scrape tokens, and raw node state JSON.'
              : 'Live Prometheus OpenMetrics (/v1/metrics) and raw node state JSON.'}
          </p>
        </div>
        <span class="mut sm-txt">{showDevDiag ? 'Hide ▾' : 'Expand ▸'}</span>
      </button>

      {#if showDevDiag}
        <div class="diag-body">
          <TelemetryPanel {onToast} />
          <div class="debug-wrap">
            <button type="button" class="link-btn" onclick={() => (showRawState = !showRawState)}>
              {showRawState ? 'Hide raw node state JSON ▾' : 'Inspect raw node state JSON ▸'}
            </button>
            {#if showRawState}
              <pre class="raw-pre mono">{JSON.stringify(s, null, 2)}</pre>
            {/if}
          </div>
        </div>
      {/if}
    </section>
  {/if}
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 960px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.35rem;
  }
  .head { display: flex; align-items: flex-start; justify-content: space-between; gap: 1rem; flex-wrap: wrap; }
  h1 { margin: 0; font-size: var(--text-heading); font-weight: 700; letter-spacing: -0.025em; }
  h2 { margin: 0 0 0.2rem; font-size: 14.5px; font-weight: 600; }
  .sub { margin: 0.25rem 0 0; color: var(--mut); }
  .seg { display: inline-flex; background: var(--bg-deep); border: 1px solid var(--line); border-radius: 8px; padding: 2px; gap: 2px; }
  .seg button { background: transparent; border: 0; color: var(--mut); font-size: var(--text-sm); font-weight: 500; padding: 0.34rem 0.85rem; border-radius: 6px; cursor: pointer; }
  .seg button.on { background: var(--surf); color: var(--ink); font-weight: 600; }
  .card-block { padding: 1.15rem 1.25rem; background: var(--surf); border: 1px solid var(--line); border-radius: var(--radius-lg); display: flex; flex-direction: column; gap: 0.85rem; }
  .block-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  .net-switch { display: flex; align-items: center; gap: 0.75rem; flex-wrap: wrap; padding-top: 0.6rem; border-top: 1px solid var(--line); }
  .acc-head { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; width: 100%; background: none; border: 0; padding: 0; color: inherit; text-align: left; cursor: pointer; }
  .diag-body { display: flex; flex-direction: column; gap: 1rem; padding-top: 0.65rem; border-top: 1px solid var(--line); }
  .add-row { display: flex; gap: 0.55rem; }
  .in { flex: 1; background: var(--bg); border: 1px solid var(--line2); border-radius: 8px; color: var(--ink); padding: 0.48rem 0.75rem; font-size: var(--text-sm); }
  .in:focus { outline: none; border-color: var(--amber); }
  .tbl-wrap { overflow-x: auto; }
  .tbl { width: 100%; border-collapse: collapse; font-size: var(--text-sm); }
  .tbl th, .tbl td { text-align: left; padding: 0.65rem 0.5rem; border-bottom: 1px solid var(--line); }
  .tbl th { color: var(--mut2); font-weight: 500; }
  .tr { text-align: right !important; }
  .h-name { font-weight: 600; color: var(--ink); }
  .h-sub { font-size: 12px; color: var(--mut2); margin-top: 2px; }
  .st { font-weight: 500; }
  .cmd-box { display: flex; align-items: center; justify-content: space-between; gap: 0.75rem; padding: 0.65rem 0.85rem; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; }
  .cmd-box code { color: var(--amber); font-size: 12.5px; overflow-x: auto; }
  .kv { margin: 0; display: grid; grid-template-columns: 140px minmax(0, 1fr); gap: 0.45rem 1rem; font-size: var(--text-sm); }
  .kv dt { color: var(--mut); }
  .kv dd { margin: 0; color: var(--ink); word-break: break-all; }
  .inline-link { background: none; border: 0; padding: 0 0 0 0.5rem; color: var(--amber); font-size: var(--text-sm); cursor: pointer; }
  .inline-link:hover { text-decoration: underline; }
  .debug-wrap { padding-top: 0.4rem; border-top: 1px solid var(--line); }
  .link-btn { background: none; border: 0; padding: 0; color: var(--mut); font-size: var(--text-sm); cursor: pointer; }
  .link-btn:hover { color: var(--ink); }
  .link-a { text-decoration: none; display: inline-flex; align-items: center; }
  .raw-pre { margin: 0.75rem 0 0; padding: 0.85rem; max-height: 360px; overflow: auto; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; font-size: 12px; color: var(--ink2); }
  .btn-pri { background: var(--amber); color: #161312; border: 0; border-radius: 8px; font-weight: 600; cursor: pointer; }
  .btn-sec { background: transparent; color: var(--ink2); border: 1px solid var(--line2); border-radius: 8px; font-weight: 500; cursor: pointer; }
  .btn-sec:hover { border-color: var(--amber); color: var(--ink); }
  .row-btn { background: transparent; border: 1px solid var(--line); border-radius: 7px; color: var(--mut); font-size: 12px; padding: 0.28rem 0.6rem; cursor: pointer; }
  .row-btn.pri { border-color: var(--amber-line); color: var(--amber); }
  .row-btn:hover:not(:disabled) { border-color: var(--amber); color: var(--ink); }
  .row-btn:disabled { opacity: 0.35; cursor: default; border-color: var(--line); color: var(--mut2); }
  .sm { padding: 0.36rem 0.75rem; font-size: var(--text-sm); }
  .sm-txt { font-size: var(--text-sm); margin: 0; }
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
  .btn-row { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
  .embed-cov { display: flex; flex-direction: column; gap: 0.35rem; }
  .cov-meta { display: flex; justify-content: space-between; align-items: center; gap: 0.5rem; color: var(--mut); }
  .cov-bar { height: 6px; background: var(--bg); border: 1px solid var(--line); border-radius: 999px; overflow: hidden; }
  .cov-fill { height: 100%; background: var(--ok); border-radius: 999px; transition: width 0.25s ease; }
  .embed-form { display: flex; flex-direction: column; gap: 0.75rem; padding-top: 0.65rem; border-top: 1px solid var(--line); }
  .embed-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 0.65rem; }
  .field { display: flex; flex-direction: column; gap: 0.3rem; font-size: 12px; color: var(--mut); }
  .chk-row { display: flex; align-items: center; gap: 0.45rem; }

  @media (max-width: 720px) {
    .page { padding: 1.1rem 1rem 2rem; }
  }
</style>
