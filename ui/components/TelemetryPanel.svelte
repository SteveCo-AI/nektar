<script lang="ts">
  import { onMount } from 'svelte'
  import { operatorFetch } from '../lib/api'
  import { fmtBytes, fmtSats, shortHost } from '../lib/format'

  interface Props {
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { onToast }: Props = $props()

  interface LocalMetrics {
    network: string
    uptimeSeconds: number
    goroutines: number
    heapAllocBytes: number
    walletConfirmedSats: number
    walletPendingSats: number
    walletUtxoCount: number
    spvTipHeight: number
    spvTipAgeSeconds: number
    spvValidTotal: number
    spvInvalidTotal: number
    activeSubscriptions: number
    gaspSyncLagSeconds: number
    sweepErrorsTotal: number
    diskFreeBytes: number
    diskFreeRatio: number
    postageDepth?: Record<string, number>
    fragmentsTotal: number
    receiptsTotal: number
    dealsTotal: number
    rawText: string
  }

  interface HubMetrics {
    url: string
    reachable: boolean
    status: string
    version?: string
    network?: string
    latencyMs: number
    gaspPeers: number
    gaspLagSeconds: number
    gaspSyncErrors: number
    sseSubscribers: number
    topics: number
    lookups: number
    tokenConfigured: boolean
    metricsStatus: 'live' | 'forbidden' | 'no_token' | 'error'
    metricsError?: string
    uptimeSeconds?: number
    goroutines?: number
    heapAllocBytes?: number
    diskFreeBytes?: number
    diskFreeRatio?: number
    spvTipHeight?: number
    spvTipAgeSeconds?: number
    records?: number
    journalLines?: number
    rawText?: string
  }

  interface SummaryPayload {
    ok: boolean
    generatedAt: number
    local: LocalMetrics
    hubs: HubMetrics[]
  }

  let data = $state<SummaryPayload | null>(null)
  let loading = $state(false)
  let errMsg = $state('')
  let autoRefresh = $state(true)
  let showLocalRaw = $state(false)
  let expandedHubRaw = $state<Record<string, boolean>>({})
  let editingTokenURL = $state('')
  let tokenDraft = $state('')
  let savingToken = $state(false)

  async function loadSummary() {
    loading = true
    errMsg = ''
    try {
      const r = await fetch('/v1/metrics/summary')
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        errMsg = j.error ?? `Failed to load telemetry (HTTP ${r.status})`
        return
      }
      data = (await r.json()) as SummaryPayload
    } catch (e) {
      errMsg = e instanceof Error ? e.message : 'Failed to fetch telemetry'
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void loadSummary()
    const timer = setInterval(() => {
      if (autoRefresh && !editingTokenURL) void loadSummary()
    }, 15000)
    return () => clearInterval(timer)
  })

  async function saveHubToken(hubURL: string, token: string) {
    savingToken = true
    try {
      const r = await operatorFetch(
        'POST',
        '/v1/metrics/hub-token',
        { url: hubURL, token: token.trim() },
        `Save Prometheus Bearer token for ${shortHost(hubURL)}`
      )
      if (!r) return
      if (!r.ok) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Could not save hub metrics token', true)
        return
      }
      editingTokenURL = ''
      tokenDraft = ''
      onToast(token.trim() ? `Saved metrics token for ${shortHost(hubURL)}` : `Cleared metrics token for ${shortHost(hubURL)}`)
      await loadSummary()
    } finally {
      savingToken = false
    }
  }

  async function copyRaw(text: string, label: string) {
    await navigator.clipboard.writeText(text).catch(() => {})
    onToast(`Copied ${label}`)
  }

  function fmtDuration(sec?: number): string {
    if (!sec || sec <= 0) return '0s'
    const s = Math.floor(sec)
    if (s < 60) return `${s}s`
    const m = Math.floor(s / 60)
    if (m < 60) return `${m}m ${s % 60}s`
    const h = Math.floor(m / 60)
    if (h < 24) return `${h}h ${m % 60}m`
    const d = Math.floor(h / 24)
    return `${d}d ${h % 24}h`
  }

  function fmtPct(ratio?: number): string {
    if (ratio === undefined || ratio <= 0) return 'n/a'
    return `${Math.round(ratio * 100)}%`
  }

  function fmtPostage(m?: Record<string, number>): string {
    if (!m) return '0'
    const entries = Object.entries(m)
    if (entries.length === 0) return '0'
    return entries.map(([k, v]) => `${k}:${Math.round(v)}`).join(' · ')
  }

  const updatedLabel = $derived(
    data?.generatedAt ? new Date(data.generatedAt * 1000).toLocaleTimeString() : '—'
  )
</script>

<section class="card-block">
  <div class="block-head">
    <div>
      <h2>Local Node Prometheus Telemetry</h2>
      <p class="mut sm-txt">
        Live OpenMetrics scraped from <code class="mono">/v1/metrics</code> · updated {updatedLabel}
      </p>
    </div>
    <div class="btn-row">
      <label class="auto-chk sm-txt mut">
        <input type="checkbox" bind:checked={autoRefresh} />
        Auto 15s
      </label>
      <button type="button" class="btn-sec sm" disabled={loading} onclick={() => void loadSummary()}>
        {loading ? 'Scraping…' : 'Refresh'}
      </button>
    </div>
  </div>

  {#if errMsg}
    <p class="bad sm-txt">{errMsg}</p>
  {:else if data?.local}
    {@const loc = data.local}
    <div class="stat-grid">
      <div class="stat">
        <span class="stat-k">Uptime</span>
        <strong class="stat-v num">{fmtDuration(loc.uptimeSeconds)}</strong>
        <span class="stat-sub">{loc.network}</span>
      </div>
      <div class="stat">
        <span class="stat-k">Go Runtime</span>
        <strong class="stat-v num">{Math.round(loc.goroutines)} <small>goroutines</small></strong>
        <span class="stat-sub">Heap {fmtBytes(loc.heapAllocBytes)}</span>
      </div>
      <div class="stat">
        <span class="stat-k">Wallet (Confirmed)</span>
        <strong class="stat-v num">{fmtSats(Math.round(loc.walletConfirmedSats))}</strong>
        <span class="stat-sub">Pending {fmtSats(Math.round(loc.walletPendingSats))} · {Math.round(loc.walletUtxoCount)} UTXOs</span>
      </div>
      <div class="stat">
        <span class="stat-k">SPV Tip</span>
        <strong class="stat-v num">{loc.spvTipHeight > 0 ? `#${Math.round(loc.spvTipHeight).toLocaleString()}` : 'n/a'}</strong>
        <span class="stat-sub">
          {loc.spvTipHeight > 0 ? `Age ${fmtDuration(loc.spvTipAgeSeconds)}` : 'Local / memory chain'}
        </span>
      </div>
      <div class="stat">
        <span class="stat-k">SPV Verifications</span>
        <strong class="stat-v num">
          <span class="ok">{Math.round(loc.spvValidTotal)}</span> /
          <span class:bad={loc.spvInvalidTotal > 0}>{Math.round(loc.spvInvalidTotal)}</span>
        </strong>
        <span class="stat-sub">Valid / invalid+timeout</span>
      </div>
      <div class="stat">
        <span class="stat-k">Postage Trees</span>
        <strong class="stat-v mono sm-v">{fmtPostage(loc.postageDepth)}</strong>
        <span class="stat-sub">Remaining carrier slots</span>
      </div>
      <div class="stat">
        <span class="stat-k">Active Streams</span>
        <strong class="stat-v num">{Math.round(loc.activeSubscriptions)}</strong>
        <span class="stat-sub">GASP lag {fmtDuration(loc.gaspSyncLagSeconds)} · sweep errs {Math.round(loc.sweepErrorsTotal)}</span>
      </div>
      <div class="stat">
        <span class="stat-k">Disk Free</span>
        <strong class="stat-v num" class:bad={loc.diskFreeRatio > 0 && loc.diskFreeRatio < 0.1}>
          {loc.diskFreeBytes > 0 ? fmtBytes(loc.diskFreeBytes) : 'n/a'}
        </strong>
        <span class="stat-sub">{loc.diskFreeRatio > 0 ? `${fmtPct(loc.diskFreeRatio)} available` : 'Local mount'}</span>
      </div>
    </div>

    <div class="debug-wrap">
      <div class="raw-head">
        <button type="button" class="link-btn" onclick={() => (showLocalRaw = !showLocalRaw)}>
          {showLocalRaw ? 'Hide raw /v1/metrics (OpenMetrics) ▾' : 'Inspect raw /v1/metrics (OpenMetrics) ▸'}
        </button>
        {#if showLocalRaw}
          <button type="button" class="row-btn" onclick={() => void copyRaw(loc.rawText, 'local /v1/metrics')}>Copy</button>
        {/if}
      </div>
      {#if showLocalRaw}
        <pre class="raw-pre mono">{loc.rawText}</pre>
      {/if}
    </div>
  {:else}
    <p class="mut sm-txt">Loading Prometheus metrics…</p>
  {/if}
</section>

<section class="card-block">
  <div class="block-head">
    <div>
      <h2>Remote Hub Fleet Metrics</h2>
      <p class="mut sm-txt">
        Scraped server-side from connected Hubs (<code class="mono">/readyz</code> + Bearer-authenticated <code class="mono">/metrics</code>). Tokens stay encrypted in local SQLite.
      </p>
    </div>
  </div>

  {#if data?.hubs && data.hubs.length > 0}
    <div class="hub-list">
      {#each data.hubs as h (h.url)}
        <div class="hub-card">
          <div class="hub-top">
            <div>
              <div class="hub-title">
                <span class="h-name">{shortHost(h.url)}</span>
                <span class="pill" class:pill-ok={h.reachable && h.status === 'ready'} class:pill-bad={!h.reachable}>
                  {h.reachable ? h.status : 'offline'}
                </span>
                {#if h.version}
                  <span class="mut sm-txt mono">v{h.version}</span>
                {/if}
                {#if h.reachable}
                  <span class="mut sm-txt num">{h.latencyMs}ms</span>
                {/if}
              </div>
              <div class="hub-sub sm-txt mut">
                GASP peers: <strong>{h.gaspPeers}</strong> ·
                lag: <strong class:ok={h.gaspLagSeconds <= 60} class:amber={h.gaspLagSeconds > 60}>{h.gaspLagSeconds}s</strong> ·
                sync errors: <strong class:amber={h.gaspSyncErrors > 0}>{h.gaspSyncErrors}</strong> ·
                SSE subs: <strong>{h.sseSubscribers}</strong> ·
                topics/lookups: <strong>{h.topics}/{h.lookups}</strong>
              </div>
            </div>

            <div class="btn-row">
              <span
                class="pill"
                class:pill-ok={h.metricsStatus === 'live'}
                class:pill-bad={h.metricsStatus === 'forbidden' || h.metricsStatus === 'error'}
              >
                {h.metricsStatus === 'live'
                  ? 'Prometheus Live'
                  : h.metricsStatus === 'forbidden'
                    ? 'Token Rejected'
                    : h.metricsStatus === 'error'
                      ? 'Scrape Error'
                      : 'Readyz Only'}
              </span>
              <button
                type="button"
                class="row-btn"
                onclick={() => {
                  editingTokenURL = editingTokenURL === h.url ? '' : h.url
                  tokenDraft = ''
                }}
              >
                {h.tokenConfigured ? 'Update Token' : 'Set Token'}
              </button>
            </div>
          </div>

          {#if h.metricsError}
            <p class="bad sm-txt">{h.metricsError}</p>
          {/if}

          {#if editingTokenURL === h.url}
            <form
              class="tok-row"
              onsubmit={(e) => {
                e.preventDefault()
                void saveHubToken(h.url, tokenDraft)
              }}
            >
              <input
                type="password"
                class="in"
                bind:value={tokenDraft}
                placeholder="Paste OVERLAY_METRICS_TOKEN (leave blank to clear)"
              />
              <button type="submit" class="btn-pri sm" disabled={savingToken}>
                {savingToken ? 'Saving…' : 'Save'}
              </button>
              {#if h.tokenConfigured}
                <button type="button" class="btn-sec sm" disabled={savingToken} onclick={() => void saveHubToken(h.url, '')}>
                  Clear
                </button>
              {/if}
            </form>
          {/if}

          {#if h.metricsStatus === 'live'}
            <div class="mini-grid">
              <div class="mini">
                <span class="stat-k">Uptime</span>
                <strong class="num">{fmtDuration(h.uptimeSeconds)}</strong>
              </div>
              <div class="mini">
                <span class="stat-k">Disk Free</span>
                <strong class="num" class:bad={(h.diskFreeRatio ?? 1) < 0.1}>
                  {fmtBytes(h.diskFreeBytes ?? 0)} ({fmtPct(h.diskFreeRatio)})
                </strong>
              </div>
              <div class="mini">
                <span class="stat-k">SPV Tip</span>
                <strong class="num">
                  {h.spvTipHeight ? `#${Math.round(h.spvTipHeight).toLocaleString()}` : 'n/a'}
                </strong>
              </div>
              <div class="mini">
                <span class="stat-k">Records / Journal</span>
                <strong class="num">{Math.round(h.records ?? 0)} / {Math.round(h.journalLines ?? 0)}</strong>
              </div>
              <div class="mini">
                <span class="stat-k">Go Runtime</span>
                <strong class="num">{Math.round(h.goroutines ?? 0)} gr · {fmtBytes(h.heapAllocBytes ?? 0)}</strong>
              </div>
            </div>

            {#if h.rawText}
              <div class="debug-wrap">
                <div class="raw-head">
                  <button
                    type="button"
                    class="link-btn"
                    onclick={() => (expandedHubRaw[h.url] = !expandedHubRaw[h.url])}
                  >
                    {expandedHubRaw[h.url] ? 'Hide raw /metrics ▾' : 'Inspect raw /metrics ▸'}
                  </button>
                  {#if expandedHubRaw[h.url]}
                    <button type="button" class="row-btn" onclick={() => void copyRaw(h.rawText ?? '', `${shortHost(h.url)} /metrics`)}>
                      Copy
                    </button>
                  {/if}
                </div>
                {#if expandedHubRaw[h.url]}
                  <pre class="raw-pre mono">{h.rawText}</pre>
                {/if}
              </div>
            {/if}
          {/if}
        </div>
      {/each}
    </div>
  {:else if data}
    <p class="mut sm-txt">No remote Hubs configured for this network profile.</p>
  {/if}
</section>

<style>
  .card-block { padding: 1.15rem 1.25rem; background: var(--surf); border: 1px solid var(--line); border-radius: var(--radius-lg); display: flex; flex-direction: column; gap: 0.9rem; }
  .block-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  h2 { margin: 0 0 0.2rem; font-size: 14.5px; font-weight: 600; }
  .btn-row { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
  .auto-chk { display: inline-flex; align-items: center; gap: 0.35rem; cursor: pointer; }
  .stat-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(185px, 1fr)); gap: 0.65rem; }
  .stat { padding: 0.7rem 0.85rem; background: var(--bg); border: 1px solid var(--line); border-radius: 9px; display: flex; flex-direction: column; gap: 0.2rem; }
  .stat-k { font-size: 11.5px; color: var(--mut); text-transform: uppercase; letter-spacing: 0.03em; }
  .stat-v { font-size: 15px; font-weight: 600; color: var(--ink); }
  .stat-v small { font-size: 11.5px; font-weight: 500; color: var(--mut); }
  .sm-v { font-size: 12.5px; word-break: break-word; }
  .stat-sub { font-size: 11.5px; color: var(--mut2); }
  .hub-list { display: flex; flex-direction: column; gap: 0.75rem; }
  .hub-card { padding: 0.9rem 1rem; background: var(--bg); border: 1px solid var(--line); border-radius: 10px; display: flex; flex-direction: column; gap: 0.65rem; }
  .hub-top { display: flex; align-items: flex-start; justify-content: space-between; gap: 0.75rem; flex-wrap: wrap; }
  .hub-title { display: flex; align-items: center; gap: 0.5rem; flex-wrap: wrap; }
  .h-name { font-weight: 600; color: var(--ink); font-size: 14px; }
  .hub-sub { margin-top: 0.25rem; }
  .pill { font-size: 11px; font-weight: 600; padding: 0.14rem 0.5rem; border-radius: 999px; border: 1px solid var(--line2); color: var(--mut); background: var(--surf); }
  .pill-ok { color: var(--ok); border-color: rgba(74, 222, 128, 0.35); }
  .pill-bad { color: var(--bad); border-color: rgba(248, 113, 113, 0.35); }
  .tok-row { display: flex; gap: 0.5rem; flex-wrap: wrap; }
  .in { flex: 1; min-width: 220px; background: var(--surf); border: 1px solid var(--line2); border-radius: 8px; color: var(--ink); padding: 0.44rem 0.7rem; font-size: var(--text-sm); }
  .in:focus { outline: none; border-color: var(--amber); }
  .mini-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(145px, 1fr)); gap: 0.5rem; padding-top: 0.45rem; border-top: 1px solid var(--line); }
  .mini { display: flex; flex-direction: column; gap: 0.15rem; font-size: 13px; color: var(--ink); }
  .debug-wrap { padding-top: 0.45rem; border-top: 1px solid var(--line); }
  .raw-head { display: flex; align-items: center; justify-content: space-between; gap: 0.5rem; }
  .link-btn { background: none; border: 0; padding: 0; color: var(--mut); font-size: var(--text-sm); cursor: pointer; }
  .link-btn:hover { color: var(--ink); }
  .raw-pre { margin: 0.65rem 0 0; padding: 0.8rem; max-height: 320px; overflow: auto; background: var(--bg-deep); border: 1px solid var(--line); border-radius: 8px; font-size: 11.5px; color: var(--ink2); white-space: pre; }
  .btn-pri { background: var(--amber); color: #161312; border: 0; border-radius: 8px; font-weight: 600; cursor: pointer; }
  .btn-sec { background: transparent; color: var(--ink2); border: 1px solid var(--line2); border-radius: 8px; font-weight: 500; cursor: pointer; }
  .btn-sec:hover { border-color: var(--amber); color: var(--ink); }
  .row-btn { background: transparent; border: 1px solid var(--line); border-radius: 7px; color: var(--mut); font-size: 12px; padding: 0.25rem 0.55rem; cursor: pointer; }
  .row-btn:hover:not(:disabled) { border-color: var(--amber); color: var(--ink); }
  .sm { padding: 0.34rem 0.72rem; font-size: var(--text-sm); }
  .sm-txt { font-size: var(--text-sm); margin: 0; }
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .bad { color: var(--bad); }
</style>
