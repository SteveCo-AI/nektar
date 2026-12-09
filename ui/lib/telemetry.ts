import type { HubTelemetryEntry, TelemetrySnapshot } from './types'

export type AlertSeverity = 'critical' | 'warning'
type AlertStatus = 'ok' | 'firing'

export type EvaluatedAlertRule = {
  name: string
  severity: AlertSeverity
  status: AlertStatus
  expr: string
  forWindow: string
  currentValue: string
  thresholdLabel: string
  summary: string
  category: 'hubs' | 'anchoring' | 'wallet' | 'runtime'
}

export type HubFilterState = 'all' | 'connected' | 'offline'

export function fmtDurationSec(sec: number): string {
  const s = Math.max(0, Math.floor(sec))
  if (s < 60) return `${s}s`
  const m = Math.floor(s / 60)
  const remS = s % 60
  if (m < 60) return remS > 0 ? `${m}m ${remS}s` : `${m}m`
  const h = Math.floor(m / 60)
  const remM = m % 60
  if (h < 24) return remM > 0 ? `${h}h ${remM}m` : `${h}h`
  const d = Math.floor(h / 24)
  return `${d}d ${h % 24}h`
}

export function fmtBytesCompact(bytes: number): string {
  const n = Math.max(0, bytes)
  if (n >= 1024 ** 3) return `${(n / 1024 ** 3).toFixed(1)} GiB`
  if (n >= 1024 ** 2) return `${(n / 1024 ** 2).toFixed(1)} MiB`
  if (n >= 1024) return `${(n / 1024).toFixed(1)} KiB`
  return `${n} B`
}

/**
 * Evaluates all 16 Prometheus alert rules from ops/alerts.yml against a live TelemetrySnapshot.
 */
export function evaluateAlertRules(snap: TelemetrySnapshot): EvaluatedAlertRule[] {
  const m = snap.metrics
  const spendRatio = m.spendGuardDailyCapSats > 0 ? m.spendGuardSpentSats / m.spendGuardDailyCapSats : 0
  const sponsorMargin = m.sponsorReserveFloorSats > 0 ? m.sponsorBalanceSats / m.sponsorReserveFloorSats : 2

  return [
    {
      name: 'NektarPendingAnchorsStuck',
      severity: 'critical',
      status: m.pendingAnchors > 0 ? 'firing' : 'ok',
      expr: 'nektar_pending_anchors > 0',
      forWindow: '10m',
      currentValue: `${m.pendingAnchors}`,
      thresholdLabel: '= 0',
      summary: 'In-flight anchor batch stuck in pending_anchors — check broadcaster and wallet recovery.',
      category: 'anchoring'
    },
    {
      name: 'NektarUnsettledAnchorsHigh',
      severity: 'warning',
      status: m.unsettledAnchors > 50 ? 'firing' : 'ok',
      expr: 'nektar_unsettled_anchors > 50',
      forWindow: '15m',
      currentValue: `${m.unsettledAnchors}`,
      thresholdLabel: '≤ 50',
      summary: 'Many broadcast anchors without a mined BUMP — mining stalled or header sync delayed.',
      category: 'anchoring'
    },
    {
      name: 'NektarUnsettledAnchorsSpike',
      severity: 'warning',
      status: m.unsettledAnchors > 10 ? 'firing' : 'ok',
      expr: 'delta(nektar_unsettled_anchors[5m]) > 10',
      forWindow: '5m',
      currentValue: `${m.unsettledAnchors}`,
      thresholdLabel: 'Δ ≤ 10 / 5m',
      summary: 'Unsettled anchors jumped sharply — verify broadcaster and proof refresh health.',
      category: 'anchoring'
    },
    {
      name: 'NektarUnanchoredBacklog',
      severity: 'warning',
      status: m.unanchoredFragments > 500 ? 'firing' : 'ok',
      expr: 'nektar_unanchored_fragments > 500',
      forWindow: '30m',
      currentValue: `${m.unanchoredFragments}`,
      thresholdLabel: '≤ 500',
      summary: 'Unanchored fragment backlog growing — check 20s anchor cadence and wallet balance.',
      category: 'anchoring'
    },
    {
      name: 'NektarFeeBalanceLow',
      severity: 'warning',
      status: m.feeBalanceSats < 5000 ? 'firing' : 'ok',
      expr: 'nektar_fee_balance_sats < 5000',
      forWindow: '30m',
      currentValue: `${m.feeBalanceSats.toLocaleString('en-US')}s`,
      thresholdLabel: '≥ 5,000s',
      summary: 'Wallet fee balance below 5,000 sats — top up the node funding address.',
      category: 'wallet'
    },
    {
      name: 'NektarWalletUTXOsDepleted',
      severity: 'warning',
      status: m.walletUtxos < 2 ? 'firing' : 'ok',
      expr: 'nektar_wallet_utxos < 2',
      forWindow: '15m',
      currentValue: `${m.walletUtxos}`,
      thresholdLabel: '≥ 2 UTXOs',
      summary: 'Wallet has fewer than 2 spendable UTXOs — concurrent anchoring or trading may contend.',
      category: 'wallet'
    },
    {
      name: 'NektarSpendGuardNearDailyCap',
      severity: 'warning',
      status: m.spendGuardDailyCapSats > 0 && spendRatio > 0.9 ? 'firing' : 'ok',
      expr: 'nektar_spend_guard_spent_sats / nektar_spend_guard_daily_cap_sats > 0.9',
      forWindow: '5m',
      currentValue: `${(spendRatio * 100).toFixed(1)}%`,
      thresholdLabel: '≤ 90%',
      summary: 'SpendGuard daily satoshi budget is over 90% consumed.',
      category: 'wallet'
    },
    {
      name: 'NektarWorkflowsDetached',
      severity: 'critical',
      status: snap.marketEnabled && m.workflowsAttached === 0 ? 'firing' : 'ok',
      expr: 'nektar_workflows_attached == 0',
      forWindow: '5m',
      currentValue: !snap.marketEnabled ? 'memory-mode' : m.workflowsAttached === 1 ? 'attached' : 'detached',
      thresholdLabel: 'attached (1)',
      summary: 'Durable execution plane is detached — live market trades will refuse to execute.',
      category: 'runtime'
    },
    {
      name: 'NektarRestartLoop',
      severity: 'critical',
      status: snap.uptimeSeconds === 0 ? 'firing' : 'ok',
      expr: 'resets(nektar_uptime_seconds[15m]) >= 2',
      forWindow: '1m',
      currentValue: fmtDurationSec(snap.uptimeSeconds),
      thresholdLabel: '< 2 resets / 15m',
      summary: 'Nektar daemon restarted repeatedly within 15 minutes.',
      category: 'runtime'
    },
    {
      name: 'NektarGASPSyncLagHigh',
      severity: 'warning',
      status: m.hubGaspLagSeconds > 300 ? 'firing' : 'ok',
      expr: 'nektar_hub_gasp_lag_seconds > 300',
      forWindow: '5m',
      currentValue: `${m.hubGaspLagSeconds}s`,
      thresholdLabel: '≤ 300s',
      summary: 'BRC-88 GASP replica synchronization lag exceeds 5m between peer hubs.',
      category: 'hubs'
    },
    {
      name: 'NektarGASPSyncErrorsRising',
      severity: 'warning',
      status: m.hubGaspErrorsTotal >= 3 ? 'firing' : 'ok',
      expr: 'delta(nektar_hub_gasp_errors_total[15m]) >= 3',
      forWindow: '2m',
      currentValue: `${m.hubGaspErrorsTotal}`,
      thresholdLabel: '< 3 / 15m',
      summary: 'Repeated BRC-88 GASP or Replayer synchronization failures against peer hubs.',
      category: 'hubs'
    },
    {
      name: 'NektarSPVHeaderStale',
      severity: 'critical',
      status: m.spvTipAgeSeconds > 7200 ? 'firing' : 'ok',
      expr: 'nektar_spv_tip_age_seconds > 7200',
      forWindow: '5m',
      currentValue: fmtDurationSec(m.spvTipAgeSeconds),
      thresholdLabel: '≤ 2h',
      summary: 'Witnessed BSV PoW block header tip is older than 2 hours — inspect header witnesses.',
      category: 'anchoring'
    },
    {
      name: 'NektarSponsorReserveLow',
      severity: 'warning',
      status: m.sponsorReserveFloorSats > 0 && sponsorMargin < 1.15 ? 'firing' : 'ok',
      expr: 'nektar_sponsor_balance_sats < (nektar_sponsor_reserve_floor_sats * 1.15)',
      forWindow: '10m',
      currentValue: `${m.sponsorBalanceSats.toLocaleString('en-US')}s`,
      thresholdLabel: `≥ ${Math.ceil(m.sponsorReserveFloorSats * 1.15).toLocaleString('en-US')}s`,
      summary: 'Hub treasury wallet is within 15% of the protected sponsor reserve floor.',
      category: 'hubs'
    },
    {
      name: 'NektarDiskSpaceLow',
      severity: 'critical',
      status: (m.diskFreeBytes > 0 && m.diskFreeBytes < 5_368_709_120) || (m.diskFreeRatio > 0 && m.diskFreeRatio < 0.08) ? 'firing' : 'ok',
      expr: 'nektar_disk_free_bytes < 5 GiB or nektar_disk_free_ratio < 0.08',
      forWindow: '5m',
      currentValue: `${fmtBytesCompact(m.diskFreeBytes)} (${Math.round(m.diskFreeRatio * 100)}%)`,
      thresholdLabel: '≥ 5 GiB / 8%',
      summary: 'Free disk capacity below 5 GiB or 8% — SQLite WAL and bstore circuit breakers will engage.',
      category: 'runtime'
    },
    {
      name: 'NektarARCBreakersOpen',
      severity: 'critical',
      status: m.arcEndpointsTotal > 0 && m.arcEndpointsHealthy === 0 ? 'firing' : 'ok',
      expr: 'nektar_arc_endpoints_total > 0 and nektar_arc_endpoints_healthy == 0',
      forWindow: '3m',
      currentValue: `${m.arcEndpointsHealthy} / ${m.arcEndpointsTotal} healthy`,
      thresholdLabel: '≥ 1 healthy',
      summary: 'Zero healthy BSV ARC broadcaster endpoints available (circuit breaker tripped).',
      category: 'anchoring'
    },
    {
      name: 'NektarSQLiteWALBloated',
      severity: 'warning',
      status: m.sqliteWalBytes > 134_217_728 ? 'firing' : 'ok',
      expr: 'nektar_sqlite_wal_bytes > 134217728',
      forWindow: '15m',
      currentValue: fmtBytesCompact(m.sqliteWalBytes),
      thresholdLabel: '≤ 128 MiB',
      summary: 'nektar.sqlite-wal exceeds 128 MiB — check for long-running readers starving WAL checkpoints.',
      category: 'runtime'
    }
  ]
}

export function filterHubTelemetry(
  hubs: HubTelemetryEntry[],
  opts: { query: string; status: HubFilterState }
): HubTelemetryEntry[] {
  const q = opts.query.trim().toLowerCase()
  return hubs.filter((h) => {
    if (opts.status === 'connected' && !h.connected) return false
    if (opts.status === 'offline' && h.connected) return false
    if (!q) return true
    const hay = `${h.name} ${h.url} ${h.provider} ${h.topics.join(' ')} ${h.feePreset}`.toLowerCase()
    return hay.includes(q)
  })
}

export function filterPrometheusLines(raw: string, query: string): string {
  const q = query.trim().toLowerCase()
  if (!q) return raw
  const lines = raw.split('\n')
  const matched: string[] = []
  for (let i = 0; i < lines.length; i++) {
    const line = lines[i]
    if (!line.trim()) continue
    if (line.toLowerCase().includes(q)) {
      matched.push(line)
    }
  }
  return matched.join('\n')
}
