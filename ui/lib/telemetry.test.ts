import test from 'node:test'
import assert from 'node:assert/strict'
import {
  evaluateAlertRules,
  filterHubTelemetry,
  filterPrometheusLines,
  fmtBytesCompact,
  fmtDurationSec
} from './telemetry.ts'
import type { TelemetrySnapshot } from './types.ts'

function makeNominalSnapshot(): TelemetrySnapshot {
  return {
    collectedAt: 1733670000,
    network: 'testnet',
    marketEnabled: true,
    uptimeSeconds: 420,
    metrics: {
      memoriesTotal: 12,
      unanchoredFragments: 1,
      anchorsTotal: 4,
      pendingAnchors: 0,
      unsettledAnchors: 0,
      receiptsTotal: 5,
      feeBalanceSats: 25000,
      walletUtxos: 6,
      spendGuardSpentSats: 400,
      spendGuardDailyCapSats: 50000,
      workflowsAttached: 1,
      hubGaspLagSeconds: 18,
      hubGaspErrorsTotal: 0,
      spvTipAgeSeconds: 120,
      sponsorBalanceSats: 148000,
      sponsorReserveFloorSats: 50000,
      diskFreeBytes: 44_000_000_000,
      diskFreeRatio: 0.68,
      arcEndpointsTotal: 2,
      arcEndpointsHealthy: 2,
      arcEndpointsOpenBreaker: 0,
      sqliteWalBytes: 4_194_304
    },
    hubs: [
      {
        url: 'https://hub.nektar.run',
        name: 'Nektar Public Testnet Hub',
        provider: 'hetzner',
        source: 'seed',
        connected: true,
        reachable: true,
        status: 'nominal',
        latencyMs: 38,
        peersCount: 14,
        topics: ['tm_nektar_market', 'tm_nektar_anchors'],
        feePreset: 'free',
        gaspLagSec: 11,
        gaspErrorsTotal: 0,
        sponsorBalanceSats: 148000,
        sponsorReserveFloorSats: 50000,
        offersCount: 2,
        requestsCount: 1,
        toolsCount: 2,
        lastSyncAt: 1733669989,
        lastProbedAt: 1733669995
      },
      {
        url: 'https://eu-overlay.nektar.run',
        name: 'EU-Central Relay',
        provider: 'gcp',
        source: 'discovered',
        connected: false,
        reachable: true,
        status: 'offline',
        latencyMs: 54,
        peersCount: 9,
        topics: ['tm_nektar_market'],
        feePreset: 'termsroute',
        gaspLagSec: 0,
        gaspErrorsTotal: 0,
        sponsorBalanceSats: 92400,
        sponsorReserveFloorSats: 50000,
        offersCount: 1,
        requestsCount: 1,
        toolsCount: 0,
        lastSyncAt: 1733669980,
        lastProbedAt: 1733669995
      }
    ],
    arcEndpoints: [
      {
        name: 'TAAL ARC Primary',
        url: 'https://arc-test.taal.com/v1',
        healthy: true,
        breakerOpen: false,
        latencyMs: 64,
        lastBroadcastAt: 1733669900
      }
    ]
  }
}

test('evaluateAlertRules returns all 16 ops/alerts.yml rules with 0 firing on nominal node', () => {
  const rules = evaluateAlertRules(makeNominalSnapshot())
  assert.equal(rules.length, 16)
  assert.equal(rules.filter((r) => r.status === 'firing').length, 0)
})

test('evaluateAlertRules fires exact critical and warning alerts when thresholds trip', () => {
  const snap = makeNominalSnapshot()
  snap.metrics.hubGaspLagSeconds = 420
  snap.metrics.spendGuardSpentSats = 46_000
  snap.metrics.arcEndpointsHealthy = 0
  snap.metrics.diskFreeBytes = 2_000_000_000
  snap.metrics.sqliteWalBytes = 200_000_000
  snap.metrics.feeBalanceSats = 1200

  const rules = evaluateAlertRules(snap)
  const firingNames = rules.filter((r) => r.status === 'firing').map((r) => r.name)

  assert.ok(firingNames.includes('NektarGASPSyncLagHigh'))
  assert.ok(firingNames.includes('NektarSpendGuardNearDailyCap'))
  assert.ok(firingNames.includes('NektarARCBreakersOpen'))
  assert.ok(firingNames.includes('NektarDiskSpaceLow'))
  assert.ok(firingNames.includes('NektarSQLiteWALBloated'))
  assert.ok(firingNames.includes('NektarFeeBalanceLow'))
  assert.equal(firingNames.length, 6)
})

test('filterHubTelemetry filters by connection status and provider/topic search query', () => {
  const snap = makeNominalSnapshot()
  assert.equal(filterHubTelemetry(snap.hubs, { query: '', status: 'all' }).length, 2)
  assert.equal(filterHubTelemetry(snap.hubs, { query: '', status: 'connected' }).length, 1)
  assert.equal(filterHubTelemetry(snap.hubs, { query: '', status: 'offline' }).length, 1)
  assert.equal(filterHubTelemetry(snap.hubs, { query: 'gcp', status: 'all' })[0]?.url, 'https://eu-overlay.nektar.run')
  assert.equal(filterHubTelemetry(snap.hubs, { query: 'tm_nektar_anchors', status: 'all' }).length, 1)
})

test('evaluateAlertRules does not fire NektarWorkflowsDetached in memory-only mode', () => {
  const snap = makeNominalSnapshot()
  snap.marketEnabled = false
  snap.metrics.workflowsAttached = 0
  const rules = evaluateAlertRules(snap)
  assert.equal(rules.filter((r) => r.status === 'firing').length, 0)
})

test('filterPrometheusLines and formatters work cleanly', () => {
  const raw = '# HELP nektar_hub_gasp_lag_seconds Lag\nnektar_hub_gasp_lag_seconds 18\nnektar_memories_total 4'
  assert.equal(filterPrometheusLines(raw, 'gasp'), '# HELP nektar_hub_gasp_lag_seconds Lag\nnektar_hub_gasp_lag_seconds 18')
  assert.equal(fmtDurationSec(45), '45s')
  assert.equal(fmtDurationSec(125), '2m 5s')
  assert.equal(fmtBytesCompact(4_194_304), '4.0 MiB')
})
