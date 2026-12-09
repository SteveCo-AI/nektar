<script lang="ts">
  import { onMount } from 'svelte'
  import type { TelemetrySnapshot } from '../lib/types'
  import {
    evaluateAlertRules,
    filterHubTelemetry,
    filterPrometheusLines,
    fmtBytesCompact,
    fmtDurationSec,
    type AlertSeverity,
    type HubFilterState
  } from '../lib/telemetry'
  import { agoUnix, fmtCompactSats, shortHost } from '../lib/format'
  import { operatorFetch } from '../lib/api'

  interface Props {
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { onRefresh, onToast }: Props = $props()

  type SubView = 'overview' | 'alerts' | 'prometheus'
  type AlertFilter = 'all' | 'firing' | AlertSeverity

  let snapshot = $state<TelemetrySnapshot | null>(null)
  let rawProm = $state('')
  let loading = $state(true)
  let loadErr = $state('')
  let busy = $state(false)
  let hubBusyUrl = $state('')
  let view = $state<SubView>('overview')
  let hubQuery = $state('')
  let hubStatusFilter = $state<HubFilterState>('all')
  let newHubUrl = $state('')
  let alertFilter = $state<AlertFilter>('all')
  let promQuery = $state('')
  let showScrapeConfig = $state(false)

  const alerts = $derived(snapshot ? evaluateAlertRules(snapshot) : [])
  const firingAlerts = $derived(alerts.filter((a) => a.status === 'firing'))
  const filteredAlerts = $derived.by(() => {
    if (alertFilter === 'all') return alerts
    if (alertFilter === 'firing') return firingAlerts
    return alerts.filter((a) => a.severity === alertFilter)
  })

  const filteredHubs = $derived(
    snapshot ? filterHubTelemetry(snapshot.hubs, { query: hubQuery, status: hubStatusFilter }) : []
  )
  const connectedHubCount = $derived(snapshot ? snapshot.hubs.filter((h) => h.connected).length : 0)
  const filteredProm = $derived(filterPrometheusLines(rawProm, promQuery))

  const spendPct = $derived.by(() => {
    if (!snapshot) return 0
    const cap = snapshot.metrics.spendGuardDailyCapSats
    if (cap <= 0) return 0
    return Math.min(100, Math.round((snapshot.metrics.spendGuardSpentSats / cap) * 1000) / 10)
  })

  const walPct = $derived.by(() => {
    if (!snapshot) return 0
    return Math.min(100, Math.round((snapshot.metrics.sqliteWalBytes / 134_217_728) * 1000) / 10)
  })

  async function loadTelemetry(silent = false) {
    if (!silent) loading = true
    loadErr = ''
    try {
      const [tRes, mRes] = await Promise.all([fetch('/v1/telemetry'), fetch('/v1/metrics')])
      if (!tRes.ok) throw new Error(`Telemetry request failed (${tRes.status})`)
      snapshot = (await tRes.json()) as TelemetrySnapshot
      if (mRes.ok) rawProm = await mRes.text()
    } catch (err) {
      loadErr = err instanceof Error ? err.message : 'Failed to load telemetry'
    } finally {
      loading = false
    }
  }

  async function probeAllHubs() {
    if (busy) return
    busy = true
    try {
      const r = await operatorFetch('POST', '/v1/hubs/probe', {}, 'Probe overlay hubs')
      if (!r) return
      const data = (await r.json().catch(() => ({}))) as { ok?: boolean; telemetry?: TelemetrySnapshot; error?: string }
      if (!r.ok) {
        onToast(data.error ?? 'Hub probe failed', true)
        return
      }
      if (data.telemetry) snapshot = data.telemetry
      const mRes = await fetch('/v1/metrics')
      if (mRes.ok) rawProm = await mRes.text()
      onToast('Probed all configured overlay hubs')
    } finally {
      busy = false
    }
  }

  async function syncHub(url: string) {
    if (hubBusyUrl) return
    hubBusyUrl = url
    try {
      const r = await operatorFetch('POST', '/v1/hubs/sync', { url }, `Sync ${shortHost(url)}`)
      if (!r) return
      const data = (await r.json().catch(() => ({}))) as { ok?: boolean; telemetry?: TelemetrySnapshot; error?: string }
      if (!r.ok) {
        onToast(data.error ?? 'GASP sync failed', true)
        return
      }
      if (data.telemetry) snapshot = data.telemetry
      const mRes = await fetch('/v1/metrics')
      if (mRes.ok) rawProm = await mRes.text()
      onToast(`BRC-88 GASP synced · ${shortHost(url)}`)
    } finally {
      hubBusyUrl = ''
    }
  }

  async function toggleHubConnection(url: string, currentlyConnected: boolean) {
    if (hubBusyUrl) return
    hubBusyUrl = url
    try {
      if (currentlyConnected) {
        const r = await operatorFetch('DELETE', `/v1/hubs?url=${encodeURIComponent(url)}`, undefined, `Disconnect ${shortHost(url)}`)
        if (!r) return
        if (!r.ok) {
          onToast('Could not disconnect hub', true)
          return
        }
        onToast(`Disconnected ${shortHost(url)}`)
      } else {
        const r = await operatorFetch('POST', '/v1/hubs', { url }, `Connect ${shortHost(url)}`)
        if (!r) return
        const data = (await r.json().catch(() => ({}))) as { ok?: boolean; error?: string }
        if (!r.ok) {
          onToast(data.error ?? 'Could not connect hub', true)
          return
        }
        onToast(`Connected ${shortHost(url)}`)
      }
      await Promise.all([loadTelemetry(true), onRefresh()])
    } finally {
      hubBusyUrl = ''
    }
  }

  async function addHub(e: Event) {
    e.preventDefault()
    const clean = newHubUrl.trim()
    if (!clean || busy) return
    busy = true
    try {
      const r = await operatorFetch('POST', '/v1/hubs', { url: clean }, `Join ${shortHost(clean)}`)
      if (!r) return
      const data = (await r.json().catch(() => ({}))) as { ok?: boolean; error?: string }
      if (!r.ok) {
        onToast(data.error ?? 'Could not add hub', true)
        return
      }
      newHubUrl = ''
      onToast(`Joined overlay hub ${shortHost(clean)}`)
      await Promise.all([loadTelemetry(true), onRefresh()])
    } finally {
      busy = false
    }
  }

  async function copyPromOutput() {
    if (!filteredProm) return
    try {
      await navigator.clipboard.writeText(filteredProm)
      onToast('Prometheus metrics copied')
    } catch {
      onToast('Clipboard unavailable', true)
    }
  }

  onMount(() => {
    void loadTelemetry()
  })
</script>

<section class="tel-shell" aria-label="Hubs and node telemetry">
  <header class="tel-head">
    <div class="tel-title-group">
      <h1>Hubs &amp; Node Metrics</h1>
      {#if snapshot}
        <p class="tel-sub mono num">
          <span>{connectedHubCount}/{snapshot.hubs.length} hubs online</span>
          <span class="sep" aria-hidden="true">·</span>
          <span class:ok={firingAlerts.length === 0} class:bad={firingAlerts.length > 0}>
            {firingAlerts.length}/{alerts.length} alerts firing
          </span>
          <span class="sep" aria-hidden="true">·</span>
          <span>Uptime {fmtDurationSec(snapshot.uptimeSeconds)}</span>
          <span class="sep" aria-hidden="true">·</span>
          <span>{snapshot.network === 'main' ? 'Mainnet' : snapshot.network === 'memory' || snapshot.network === 'regtest' ? 'Local (Memory)' : 'Testnet'}</span>
        </p>
      {:else if loading}
        <p class="tel-sub">Loading node &amp; hub telemetry…</p>
      {/if}
    </div>

    <div class="tel-controls">
      <div class="seg" role="tablist" aria-label="Telemetry views">
        <button
          type="button"
          role="tab"
          aria-selected={view === 'overview'}
          class:on={view === 'overview'}
          onclick={() => (view = 'overview')}
        >
          Overview
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={view === 'alerts'}
          class:on={view === 'alerts'}
          onclick={() => (view = 'alerts')}
        >
          Alert Rules ({alerts.length || 16})
        </button>
        <button
          type="button"
          role="tab"
          aria-selected={view === 'prometheus'}
          class:on={view === 'prometheus'}
          onclick={() => (view = 'prometheus')}
        >
          Prometheus
        </button>
      </div>

      <button type="button" class="btn-ghost" disabled={busy || loading} onclick={() => void loadTelemetry(true)}>
        Refresh
      </button>
      <button type="button" class="btn-primary" disabled={busy || loading} onclick={() => void probeAllHubs()}>
        {busy ? 'Probing…' : 'Probe hubs'}
      </button>
    </div>
  </header>

  {#if loadErr}
    <div class="err-box" role="alert">
      <span>{loadErr}</span>
      <button type="button" class="btn-ghost" onclick={() => void loadTelemetry()}>Retry</button>
    </div>
  {:else if loading && !snapshot}
    <div class="skeleton-strip" aria-hidden="true">
      <div class="skel-cell"></div>
      <div class="skel-cell"></div>
      <div class="skel-cell"></div>
      <div class="skel-cell"></div>
    </div>
  {:else if snapshot}
    <!-- 4-Column Single-Elevation Summary Strip -->
    <div class="kpi-strip" role="region" aria-label="Key node metrics">
      <div class="kpi-cell">
        <span class="kpi-lbl">Hub Mesh &amp; GASP Lag</span>
        <strong class="kpi-val mono num">{connectedHubCount}/{snapshot.hubs.length} online</strong>
        <span class="kpi-meta mono num">
          Max lag {snapshot.metrics.hubGaspLagSeconds}s / 300s · {snapshot.metrics.hubGaspErrorsTotal} errs
        </span>
      </div>

      <div class="kpi-cell">
        <span class="kpi-lbl">Anchoring &amp; SPV Tip</span>
        <strong class="kpi-val mono num">
          {snapshot.metrics.anchorsTotal} sealed · {snapshot.metrics.unanchoredFragments} draft
        </strong>
        <span class="kpi-meta mono num">
          Tip age {fmtDurationSec(snapshot.metrics.spvTipAgeSeconds)} · {snapshot.metrics.pendingAnchors} stuck
        </span>
      </div>

      <div class="kpi-cell">
        <span class="kpi-lbl">ARC Broadcasters &amp; Cap</span>
        <strong class="kpi-val mono num">
          {snapshot.metrics.arcEndpointsHealthy}/{snapshot.metrics.arcEndpointsTotal} ARC healthy
        </strong>
        <span class="kpi-meta mono num">
          SpendGuard {fmtCompactSats(snapshot.metrics.spendGuardSpentSats)} / {fmtCompactSats(snapshot.metrics.spendGuardDailyCapSats)}s ({spendPct}%)
        </span>
      </div>

      <div class="kpi-cell">
        <span class="kpi-lbl">SQLite WAL &amp; Disk</span>
        <strong class="kpi-val mono num">{fmtBytesCompact(snapshot.metrics.sqliteWalBytes)} WAL</strong>
        <span class="kpi-meta mono num">
          {fmtBytesCompact(snapshot.metrics.diskFreeBytes)} free ({Math.round(snapshot.metrics.diskFreeRatio * 100)}%)
        </span>
      </div>
    </div>

    {#if view === 'overview'}
      <!-- Primary Focal Panel: Overlay Hubs & BRC-88 GASP Replication -->
      <section class="panel" aria-label="Overlay hubs and BRC-88 GASP replication">
        <div class="panel-hd">
          <div>
            <h2>Overlay Hubs &amp; BRC-88 GASP Replication</h2>
            <p class="mut sm">
              Live peer latency, BRC-88 replica lag, sponsor treasury reserve margin, and subscribed LightBSV overlay topics.
            </p>
          </div>

          <div class="panel-tools">
            <input
              type="search"
              class="in-sm"
              bind:value={hubQuery}
              placeholder="Filter hubs, provider, topics…"
              aria-label="Filter overlay hubs"
            />
            <div class="seg" role="group" aria-label="Hub status filter">
              <button type="button" class:on={hubStatusFilter === 'all'} onclick={() => (hubStatusFilter = 'all')}>
                All ({snapshot.hubs.length})
              </button>
              <button type="button" class:on={hubStatusFilter === 'connected'} onclick={() => (hubStatusFilter = 'connected')}>
                Online ({connectedHubCount})
              </button>
              <button type="button" class:on={hubStatusFilter === 'offline'} onclick={() => (hubStatusFilter = 'offline')}>
                Offline ({snapshot.hubs.length - connectedHubCount})
              </button>
            </div>
          </div>
        </div>

        <div class="table-wrap">
          <table class="data-tbl hubs-tbl">
            <thead>
              <tr>
                <th>Hub &amp; Provider</th>
                <th>Status</th>
                <th class="r">Latency</th>
                <th class="r">BRC-88 GASP Lag</th>
                <th class="r">Errors</th>
                <th class="r">Sponsor Reserve</th>
                <th>Topics &amp; Depth</th>
                <th class="r">Actions</th>
              </tr>
            </thead>
            <tbody>
              {#if filteredHubs.length === 0}
                <tr>
                  <td colspan="8" class="empty-cell">
                    No overlay hubs match this filter. Clear the search query or join a hub URL below.
                  </td>
                </tr>
              {:else}
                {#each filteredHubs as h (h.url)}
                  {@const reserveRatio = h.sponsorReserveFloorSats > 0 ? h.sponsorBalanceSats / h.sponsorReserveFloorSats : 2}
                  <tr>
                    <td>
                      <div class="hub-name">{h.name}</div>
                      <div class="hub-meta mono">
                        {shortHost(h.url)} · {h.provider} · {h.feePreset} · {h.peersCount} peers
                      </div>
                    </td>
                    <td>
                      <span
                        class="state-txt mono"
                        class:ok={h.status === 'nominal'}
                        class:amber={h.status === 'degraded'}
                        class:mut={h.status === 'offline'}
                      >
                        {h.status === 'nominal' ? 'Nominal' : h.status === 'degraded' ? 'Degraded' : 'Offline'}
                      </span>
                    </td>
                    <td class="r mono num">{h.connected ? `${h.latencyMs} ms` : '—'}</td>
                    <td class="r mono num">
                      <span class:amber={h.gaspLagSec > 180} class:bad={h.gaspLagSec > 300}>
                        {h.connected ? `${h.gaspLagSec}s` : '—'}
                      </span>
                      {#if h.connected}
                        <span class="sub-cell">{agoUnix(h.lastSyncAt)}</span>
                      {/if}
                    </td>
                    <td class="r mono num" class:bad={h.gaspErrorsTotal >= 3}>{h.gaspErrorsTotal}</td>
                    <td class="r mono num">
                      <span class:amber={reserveRatio < 1.15}>
                        {fmtCompactSats(h.sponsorBalanceSats)}s
                      </span>
                      <span class="sub-cell">floor {fmtCompactSats(h.sponsorReserveFloorSats)}s</span>
                    </td>
                    <td>
                      <div class="mono sm">{h.topics.join(', ')}</div>
                      <div class="sub-cell mono num">
                        {h.offersCount} offers · {h.requestsCount} bids · {h.toolsCount} boxes
                      </div>
                    </td>
                    <td class="r">
                      <div class="row-acts">
                        <button
                          type="button"
                          class="act-btn"
                          disabled={hubBusyUrl === h.url}
                          onclick={() => void syncHub(h.url)}
                        >
                          {hubBusyUrl === h.url ? '…' : 'Sync GASP'}
                        </button>
                        <button
                          type="button"
                          class="act-btn"
                          class:mut-btn={h.connected}
                          disabled={hubBusyUrl === h.url}
                          onclick={() => void toggleHubConnection(h.url, h.connected)}
                        >
                          {h.connected ? 'Disconnect' : 'Connect'}
                        </button>
                      </div>
                    </td>
                  </tr>
                {/each}
              {/if}
            </tbody>
          </table>
        </div>

        <form class="add-hub-bar" onsubmit={(e) => void addHub(e)}>
          <label class="sr-only" for="add-hub-url">Overlay hub URL</label>
          <input
            id="add-hub-url"
            type="url"
            class="in-sm wide"
            bind:value={newHubUrl}
            placeholder="Add LightBSV overlay hub (e.g. https://overlay2.nektar.run)"
          />
          <button type="submit" class="btn-ghost" disabled={!newHubUrl.trim() || busy}>Join hub</button>
          <span class="mut sm">Multi-hub parity with <code class="mono">ops/prometheus.yml</code> scrape targets.</span>
        </form>
      </section>

      <!-- Secondary 2-Column Split -->
      <div class="two-col">
        <!-- Left: ARC Broadcasters, SpendGuard & Storage -->
        <section class="panel" aria-label="Broadcasters, SpendGuard and storage">
          <div class="panel-hd compact">
            <div>
              <h2>ARC Broadcasters &amp; Safety Guardrails</h2>
              <p class="mut sm">Broadcaster circuit breakers, SpendGuard budget, UTXOs, and SQLite WAL ceiling.</p>
            </div>
          </div>

          <div class="table-wrap">
            <table class="data-tbl compact">
              <thead>
                <tr>
                  <th>ARC Broadcaster</th>
                  <th>Breaker</th>
                  <th class="r">Latency</th>
                  <th class="r">Last Broadcast</th>
                </tr>
              </thead>
              <tbody>
                {#if (snapshot.arcEndpoints ?? []).length === 0}
                  <tr>
                    <td colspan="4" class="mut sm">No external ARC broadcasters configured in {snapshot.network === 'memory' || snapshot.network === 'regtest' ? 'local memory' : snapshot.network} mode.</td>
                  </tr>
                {:else}
                  {#each snapshot.arcEndpoints as ep (ep.url)}
                    <tr>
                      <td>
                        <div class="hub-name">{ep.name}</div>
                        <div class="hub-meta mono">{shortHost(ep.url)}</div>
                      </td>
                      <td>
                        <span class="state-txt mono" class:ok={ep.healthy && !ep.breakerOpen} class:bad={!ep.healthy || ep.breakerOpen}>
                          {ep.breakerOpen ? 'Open (Tripped)' : ep.healthy ? 'Closed · Healthy' : 'Unhealthy'}
                        </span>
                      </td>
                      <td class="r mono num">{ep.latencyMs} ms</td>
                      <td class="r mono num">{agoUnix(ep.lastBroadcastAt)}</td>
                    </tr>
                  {/each}
                {/if}
              </tbody>
            </table>
          </div>

          <div class="meter-grid">
            <div class="meter-row">
              <div class="meter-hd">
                <span>SpendGuard daily budget</span>
                <span class="mono num">
                  {snapshot.metrics.spendGuardSpentSats.toLocaleString('en-US')} / {snapshot.metrics.spendGuardDailyCapSats.toLocaleString('en-US')} sats ({spendPct}%)
                </span>
              </div>
              <div class="bar-track" aria-hidden="true">
                <div class="bar-fill" class:warn={spendPct > 75} class:bad={spendPct > 90} style={`width:${Math.max(2, spendPct)}%`}></div>
              </div>
            </div>

            <div class="meter-row">
              <div class="meter-hd">
                <span>SQLite WAL checkpoint size</span>
                <span class="mono num">
                  {fmtBytesCompact(snapshot.metrics.sqliteWalBytes)} / 128.0 MiB ({walPct}%)
                </span>
              </div>
              <div class="bar-track" aria-hidden="true">
                <div class="bar-fill" class:warn={walPct > 70} class:bad={walPct > 90} style={`width:${Math.max(2, walPct)}%`}></div>
              </div>
            </div>

            <dl class="kv-strip mono num">
              <div>
                <dt>Fee balance</dt>
                <dd class:amber={snapshot.metrics.feeBalanceSats < 5000}>{snapshot.metrics.feeBalanceSats.toLocaleString('en-US')} sats</dd>
              </div>
              <div>
                <dt>Spendable UTXOs</dt>
                <dd class:amber={snapshot.metrics.walletUtxos < 2}>{snapshot.metrics.walletUtxos}</dd>
              </div>
              <div>
                <dt>Workflows plane</dt>
                <dd class:ok={snapshot.metrics.workflowsAttached === 1} class:bad={snapshot.metrics.workflowsAttached === 0}>
                  {snapshot.metrics.workflowsAttached === 1 ? 'Attached' : 'Detached'}
                </dd>
              </div>
            </dl>
          </div>
        </section>

        <!-- Right: ops/alerts.yml Watch Summary -->
        <section class="panel" aria-label="Prometheus alert rules watch">
          <div class="panel-hd compact">
            <div>
              <h2>Alert Rules Watch (<code class="mono">ops/alerts.yml</code>)</h2>
              <p class="mut sm">
                {firingAlerts.length === 0
                  ? 'All 16 production alert thresholds are within nominal limits.'
                  : `${firingAlerts.length} alert rule(s) currently tripping configured thresholds.`}
              </p>
            </div>
            <button type="button" class="link-acc" onclick={() => (view = 'alerts')}>
              Inspect all {alerts.length} →
            </button>
          </div>

          <div class="alert-list">
            {#each (firingAlerts.length > 0 ? firingAlerts : alerts.slice(0, 6)) as rule (rule.name)}
              <div class="alert-row" class:firing={rule.status === 'firing'}>
                <div class="alert-main">
                  <div class="alert-title-row">
                    <strong class="mono">{rule.name}</strong>
                    <span class="mono sm" class:ok={rule.status === 'ok'} class:bad={rule.status === 'firing' && rule.severity === 'critical'} class:amber={rule.status === 'firing' && rule.severity === 'warning'}>
                      {rule.status === 'firing' ? `FIRING · ${rule.severity}` : 'OK'}
                    </span>
                  </div>
                  <p class="mut sm">{rule.summary}</p>
                </div>
                <div class="alert-val mono num">
                  <span>{rule.currentValue}</span>
                  <span class="sub-cell">limit {rule.thresholdLabel}</span>
                </div>
              </div>
            {/each}
          </div>
        </section>
      </div>
    {:else if view === 'alerts'}
      <!-- Full 16 Alert Rules Table -->
      <section class="panel" aria-label="All 16 Prometheus alert rules">
        <div class="panel-hd">
          <div>
            <h2>All {alerts.length} Alert Rules (<code class="mono">ops/alerts.yml</code>)</h2>
            <p class="mut sm">Live client-side evaluation of every rule defined for Prometheus scraping of <code class="mono">GET /v1/metrics</code>.</p>
          </div>
          <div class="seg" role="group" aria-label="Filter alerts">
            <button type="button" class:on={alertFilter === 'all'} onclick={() => (alertFilter = 'all')}>
              All ({alerts.length})
            </button>
            <button type="button" class:on={alertFilter === 'firing'} onclick={() => (alertFilter = 'firing')}>
              Firing ({firingAlerts.length})
            </button>
            <button type="button" class:on={alertFilter === 'critical'} onclick={() => (alertFilter = 'critical')}>
              Critical
            </button>
            <button type="button" class:on={alertFilter === 'warning'} onclick={() => (alertFilter = 'warning')}>
              Warning
            </button>
          </div>
        </div>

        <div class="table-wrap">
          <table class="data-tbl alerts-tbl">
            <thead>
              <tr>
                <th>Rule Name</th>
                <th>Severity</th>
                <th>State</th>
                <th class="r">Current</th>
                <th class="r">Target</th>
                <th class="r">For</th>
                <th>PromQL &amp; Action</th>
              </tr>
            </thead>
            <tbody>
              {#if filteredAlerts.length === 0}
                <tr>
                  <td colspan="7" class="empty-cell">No alert rules match this filter — all checked thresholds are nominal.</td>
                </tr>
              {:else}
                {#each filteredAlerts as rule (rule.name)}
                  <tr>
                    <td class="mono">{rule.name}</td>
                    <td class="mono sm" class:bad={rule.severity === 'critical'} class:amber={rule.severity === 'warning'}>
                      {rule.severity}
                    </td>
                    <td class="mono sm" class:ok={rule.status === 'ok'} class:bad={rule.status === 'firing'}>
                      {rule.status === 'firing' ? 'Firing' : 'OK'}
                    </td>
                    <td class="r mono num">{rule.currentValue}</td>
                    <td class="r mono num mut">{rule.thresholdLabel}</td>
                    <td class="r mono num mut">{rule.forWindow}</td>
                    <td>
                      <div class="mono sm expr-line">{rule.expr}</div>
                      <div class="mut sm">{rule.summary}</div>
                    </td>
                  </tr>
                {/each}
              {/if}
            </tbody>
          </table>
        </div>
      </section>
    {:else}
      <!-- Prometheus Raw /v1/metrics Output -->
      <section class="panel" aria-label="Live Prometheus scrape output">
        <div class="panel-hd">
          <div>
            <h2>Live Prometheus Scrape (<code class="mono">GET /v1/metrics</code>)</h2>
            <p class="mut sm">Direct text exposition format ready for Prometheus, VictoriaMetrics, or Grafana Agent.</p>
          </div>
          <div class="panel-tools">
            <input
              type="search"
              class="in-sm"
              bind:value={promQuery}
              placeholder="Filter metric names (e.g. gasp, arc)…"
              aria-label="Filter Prometheus metrics"
            />
            <button type="button" class="btn-ghost" onclick={() => void copyPromOutput()}>Copy</button>
            <a class="link-acc" href="/v1/metrics" target="_blank" rel="noreferrer">Open raw ↗</a>
          </div>
        </div>

        <pre class="prom-pre mono">{filteredProm || '# No matching metrics'}</pre>

        <div class="scrape-fold">
          <button type="button" class="fold-btn" onclick={() => (showScrapeConfig = !showScrapeConfig)}>
            {showScrapeConfig ? 'Hide dual-hub Prometheus scrape config ▾' : 'Dual-hub Prometheus scrape config (ops/prometheus.yml) ▸'}
          </button>
          {#if showScrapeConfig}
            <pre class="prom-pre mono compact-pre">scrape_configs:
  - job_name: nektar-overlay1-hetzner
    metrics_path: /v1/metrics
    scheme: https
    static_configs:
      - targets: ['overlay.nektar.run']
        labels: &#123; hub: overlay.nektar.run, provider: hetzner &#125;

  - job_name: nektar-overlay2-gcp
    metrics_path: /v1/metrics
    scheme: https
    static_configs:
      - targets: ['overlay2.nektar.run']
        labels: &#123; hub: overlay2.nektar.run, provider: gcp &#125;</pre>
          {/if}
        </div>
      </section>
    {/if}
  {/if}
</section>

<style>
  .tel-shell {
    max-width: 1180px;
    width: 100%;
    margin: 0 auto;
    display: flex;
    flex-direction: column;
    gap: 1.15rem;
    padding: 1.25rem 1.4rem 2.4rem;
    min-width: 0;
  }
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    padding: 0;
    margin: -1px;
    overflow: hidden;
    clip: rect(0, 0, 0, 0);
    white-space: nowrap;
    border: 0;
  }

  .tel-head {
    display: flex;
    align-items: flex-end;
    justify-content: space-between;
    gap: 1rem;
    flex-wrap: wrap;
  }
  .tel-title-group {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }
  .tel-title-group h1 {
    margin: 0;
    font-size: 1.35rem;
    font-weight: 700;
    letter-spacing: -0.025em;
    color: var(--ink);
  }
  .tel-sub {
    margin: 0;
    font-size: 12.5px;
    color: var(--mut);
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .sep {
    color: var(--mut2);
  }

  .tel-controls {
    display: flex;
    align-items: center;
    gap: 0.5rem;
    flex-wrap: wrap;
  }

  .seg {
    display: inline-flex;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 2px;
    gap: 2px;
  }
  .seg button {
    background: transparent;
    border: 0;
    border-radius: 6px;
    padding: 0.32rem 0.7rem;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), color 140ms var(--ease);
  }
  .seg button:hover {
    color: var(--ink2);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }

  .btn-primary {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.42rem 0.9rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
    transition: opacity 140ms var(--ease);
  }
  .btn-primary:hover:not(:disabled) {
    opacity: 0.9;
  }
  .btn-primary:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.38rem 0.78rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .btn-ghost:hover:not(:disabled) {
    border-color: var(--amber-line);
    color: var(--ink);
  }
  .btn-ghost:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  .kpi-strip {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
    overflow: hidden;
  }
  .kpi-cell {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    padding: 0.9rem 1.05rem;
    border-right: 1px solid var(--line);
    min-width: 0;
  }
  .kpi-cell:last-child {
    border-right: 0;
  }
  .kpi-lbl {
    font-size: 12px;
    color: var(--mut);
    font-weight: 500;
  }
  .kpi-val {
    font-size: 1rem;
    font-weight: 600;
    color: var(--ink);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .kpi-meta {
    font-size: 12px;
    color: var(--mut2);
    white-space: nowrap;
    overflow: hidden;
    text-overflow: ellipsis;
  }

  .skeleton-strip {
    display: grid;
    grid-template-columns: repeat(4, minmax(0, 1fr));
    gap: 1px;
    background: var(--line);
    border: 1px solid var(--line);
    border-radius: 10px;
    overflow: hidden;
  }
  .skel-cell {
    height: 82px;
    background: var(--surf);
  }

  .err-box {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    padding: 0.85rem 1rem;
    background: var(--bad-soft);
    border: 1px solid rgb(248 113 113 / 35%);
    border-radius: 10px;
    color: #fecaca;
    font-size: var(--text-sm);
  }

  .panel {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
    display: flex;
    flex-direction: column;
    min-width: 0;
    overflow: hidden;
  }
  .panel-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.9rem;
    flex-wrap: wrap;
    padding: 0.95rem 1.1rem;
    border-bottom: 1px solid var(--line);
  }
  .panel-hd.compact {
    padding: 0.85rem 1.05rem;
  }
  .panel-hd h2 {
    margin: 0;
    font-size: 0.98rem;
    font-weight: 600;
    letter-spacing: -0.015em;
    color: var(--ink);
  }
  .panel-hd p {
    margin: 0.18rem 0 0;
  }
  .panel-tools {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    flex-wrap: wrap;
  }

  .in-sm {
    height: 32px;
    padding: 0 0.7rem;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    font-size: var(--text-sm);
    min-width: 190px;
  }
  .in-sm.wide {
    flex: 1;
    max-width: 380px;
  }
  .in-sm:focus {
    outline: none;
    border-color: var(--amber);
  }

  .table-wrap {
    width: 100%;
    overflow-x: auto;
  }
  .data-tbl {
    width: 100%;
    border-collapse: collapse;
    font-size: var(--text-sm);
  }
  .data-tbl th {
    text-align: left;
    padding: 0.6rem 0.95rem;
    font-size: 11.5px;
    font-weight: 600;
    color: var(--mut2);
    background: rgb(0 0 0 / 16%);
    border-bottom: 1px solid var(--line);
    white-space: nowrap;
  }
  .data-tbl td {
    padding: 0.68rem 0.95rem;
    border-bottom: 1px solid var(--line);
    color: var(--ink2);
    vertical-align: middle;
  }
  .data-tbl.compact td,
  .data-tbl.compact th {
    padding: 0.58rem 0.9rem;
  }
  .data-tbl tbody tr:last-child td {
    border-bottom: 0;
  }
  .data-tbl tbody tr:hover {
    background: rgb(255 255 255 / 2%);
  }
  .data-tbl th.r,
  .data-tbl td.r {
    text-align: right;
  }

  .hub-name {
    font-weight: 600;
    color: var(--ink);
  }
  .hub-meta {
    font-size: 11.5px;
    color: var(--mut);
    margin-top: 2px;
  }
  .sub-cell {
    display: block;
    font-size: 11px;
    color: var(--mut2);
    margin-top: 2px;
  }
  .state-txt {
    font-size: 12px;
    font-weight: 600;
    white-space: nowrap;
  }

  .row-acts {
    display: inline-flex;
    align-items: center;
    justify-content: flex-end;
    gap: 0.4rem;
  }
  .act-btn {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.24rem 0.55rem;
    color: var(--ink2);
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), color 140ms var(--ease);
  }
  .act-btn:hover:not(:disabled) {
    border-color: var(--amber);
    color: var(--ink);
  }
  .act-btn.mut-btn {
    color: var(--mut);
  }
  .act-btn:disabled {
    opacity: 0.5;
    cursor: not-allowed;
  }

  .empty-cell {
    text-align: center;
    padding: 1.4rem 1rem !important;
    color: var(--mut);
  }

  .add-hub-bar {
    display: flex;
    align-items: center;
    gap: 0.6rem;
    flex-wrap: wrap;
    padding: 0.78rem 1.05rem;
    border-top: 1px solid var(--line);
    background: rgb(0 0 0 / 12%);
  }

  .two-col {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 1.1rem;
    align-items: stretch;
  }

  .meter-grid {
    display: flex;
    flex-direction: column;
    gap: 0.85rem;
    padding: 0.95rem 1.05rem 1.05rem;
    border-top: 1px solid var(--line);
    margin-top: auto;
  }
  .meter-row {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .meter-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    font-size: 12.5px;
    color: var(--ink2);
  }
  .bar-track {
    height: 6px;
    border-radius: 4px;
    background: var(--bg);
    overflow: hidden;
  }
  .bar-fill {
    height: 100%;
    border-radius: 4px;
    background: var(--ok);
  }
  .bar-fill.warn {
    background: var(--amber);
  }
  .bar-fill.bad {
    background: var(--bad);
  }

  .kv-strip {
    margin: 0.2rem 0 0;
    padding-top: 0.75rem;
    border-top: 1px solid var(--line);
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.75rem;
  }
  .kv-strip dt {
    font-size: 11px;
    color: var(--mut2);
    margin-bottom: 2px;
  }
  .kv-strip dd {
    margin: 0;
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
  }

  .alert-list {
    display: flex;
    flex-direction: column;
  }
  .alert-row {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.9rem;
    padding: 0.72rem 1.05rem;
    border-bottom: 1px solid var(--line);
  }
  .alert-row:last-child {
    border-bottom: 0;
  }
  .alert-row.firing {
    background: rgb(248 113 113 / 6%);
  }
  .alert-main {
    min-width: 0;
    flex: 1;
  }
  .alert-title-row {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    flex-wrap: wrap;
    margin-bottom: 2px;
  }
  .alert-title-row strong {
    font-size: 12.5px;
    color: var(--ink);
  }
  .alert-main p {
    margin: 0;
  }
  .alert-val {
    text-align: right;
    font-size: 12.5px;
    color: var(--ink);
    flex-shrink: 0;
  }

  .expr-line {
    color: var(--ink2);
    margin-bottom: 2px;
  }

  .prom-pre {
    margin: 0;
    padding: 1rem 1.1rem;
    background: var(--bg);
    color: var(--ink2);
    font-size: 12px;
    line-height: 1.55;
    overflow-x: auto;
    max-height: 440px;
    overflow-y: auto;
  }
  .compact-pre {
    max-height: 240px;
    border-top: 1px solid var(--line);
  }
  .scrape-fold {
    border-top: 1px solid var(--line);
  }
  .fold-btn {
    width: 100%;
    text-align: left;
    background: transparent;
    border: 0;
    padding: 0.72rem 1.05rem;
    color: var(--mut);
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
  }
  .fold-btn:hover {
    color: var(--ink);
  }

  .link-acc {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    text-decoration: none;
    white-space: nowrap;
  }
  .link-acc:hover {
    text-decoration: underline;
  }

  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  .bad {
    color: var(--bad);
  }
  .mut {
    color: var(--mut);
  }
  .sm {
    font-size: 12.5px;
  }

  @media (max-width: 960px) {
    .kpi-strip {
      grid-template-columns: repeat(2, minmax(0, 1fr));
    }
    .kpi-cell:nth-child(2) {
      border-right: 0;
    }
    .kpi-cell:nth-child(1),
    .kpi-cell:nth-child(2) {
      border-bottom: 1px solid var(--line);
    }
    .two-col {
      grid-template-columns: 1fr;
    }
  }

  @media (max-width: 640px) {
    .tel-shell {
      padding: 1rem 1rem 2rem;
    }
    .kpi-strip {
      grid-template-columns: 1fr;
    }
    .kpi-cell {
      border-right: 0;
      border-bottom: 1px solid var(--line);
    }
    .kpi-cell:last-child {
      border-bottom: 0;
    }
    .kv-strip {
      grid-template-columns: 1fr;
    }
    .in-sm {
      min-width: 0;
      width: 100%;
    }
    .hubs-tbl th:nth-child(n + 3):nth-child(-n + 7),
    .hubs-tbl td:nth-child(n + 3):nth-child(-n + 7) {
      display: none;
    }
    .alerts-tbl th:nth-child(2),
    .alerts-tbl td:nth-child(2),
    .alerts-tbl th:nth-child(n + 5),
    .alerts-tbl td:nth-child(n + 5) {
      display: none;
    }
    .data-tbl th,
    .data-tbl td {
      padding: 0.52rem 0.6rem;
    }
    .hub-meta {
      word-break: break-word;
    }
  }
</style>
