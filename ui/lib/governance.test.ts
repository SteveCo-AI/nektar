import test from 'node:test'
import assert from 'node:assert/strict'
import {
  BUILDER_PRESETS,
  buildAutomatonTrace,
  buildDerivationSteps,
  computeCombinedPolicyHash,
  detectBuilderPreset,
  detectOntologyConflict,
  detectPolicyConflicts,
  evaluateGovernanceGate,
  getBuilderPreset,
  modalityLabel,
  projectFragmentsAtBlock,
  type GovernanceRuntimeConfig
} from './governance.ts'
import type { CedarPolicyConfig } from './cedar.ts'
import type { FeedFragment } from './types.ts'

const baseCedar: CedarPolicyConfig = {
  policyId: 'pol-test',
  policyHash: 'cedar123',
  roles: ['buyer', 'seller'],
  domains: ['postgres', 'sre', 'compliance'],
  maxPerDeal: 250,
  maxPerDay: 20000,
  zeroConfMax: 1000,
  sortPreference: 'policy_fit',
  piiScrubMode: 'redact',
  requireAnchored: true,
  killSwitch: false
}

const baseGov: GovernanceRuntimeConfig = {
  activeJurisdictions: ['global', 'ch_finma'],
  deprecationHorizonDays: 30,
  quorumRequired: 2,
  quorumTotal: 3,
  quorumCoSigners: ['02a1..f9', '03b4..c1'],
  recursiveZkRoot: 'zkroot:91a2c3d4',
  privateZkDefault: false,
  pinnedSnapshotRoot: 'snap:894127',
  pinnedEmbedderId: 'bge-small-en-v1.5@sha256:4f81',
  deterministicRetrieval: true,
  strictGroundedProxy: true,
  combinedPolicyHash: 'dag:0000'
}

test('detectPolicyConflicts flags CH-FINMA SPV and quorum conflicts', () => {
  const conflicts = detectPolicyConflicts(
    { ...baseCedar, requireAnchored: false },
    { ...baseGov, activeJurisdictions: ['ch_finma', 'us_soc2'], deprecationHorizonDays: 90, quorumRequired: 1 }
  )
  assert.ok(conflicts.some((c) => c.id === 'conflict-spv-ch_finma'))
  assert.ok(conflicts.some((c) => c.id === 'conflict-finma-quorum'))
  assert.ok(conflicts.some((c) => c.id === 'conflict-soc2-horizon'))
})

test('evaluateGovernanceGate enforces Cedar ∧ PolicyDAG ∧ Jurisdiction together', () => {
  const deniedEpoch = evaluateGovernanceGate(baseCedar, baseGov, {
    action: 'buy_capsule',
    priceSats: 150,
    spentToday: 0,
    domain: 'postgres',
    sealed: true,
    sellerTrusted: true,
    offerKeyEpoch: 2,
    offerQuorumSigned: true
  })
  assert.equal(deniedEpoch.decision, 'DENY')
  assert.equal(deniedEpoch.cedarOk, true)
  assert.equal(deniedEpoch.policyDagOk, false)

  const allowed = evaluateGovernanceGate(baseCedar, baseGov, {
    action: 'buy_capsule',
    priceSats: 220,
    spentToday: 0,
    domain: 'postgres',
    sealed: true,
    sellerTrusted: true,
    offerKeyEpoch: 3,
    offerQuorumSigned: true
  })
  assert.equal(allowed.decision, 'ALLOW')
  assert.equal(allowed.combinedHash.startsWith('dag:'), true)
  assert.equal(
    allowed.combinedHash,
    computeCombinedPolicyHash(baseCedar.policyHash ?? '', baseGov.activeJurisdictions, 30, 2)
  )
})

test('detectOntologyConflict catches numeric & negation contradictions pre-commit', () => {
  const existing = [
    {
      shard: 'incident-runbook',
      seq: 1,
      text: 'Primary EU-West Postgres read replica failover requires draining PgBouncer pool for 15s before promoting standby.'
    }
  ]

  const numConflict = detectOntologyConflict(
    'EU-West Postgres failover requires draining PgBouncer pool for 60s before promoting standby.',
    existing
  )
  assert.equal(numConflict.consistent, false)
  assert.equal(numConflict.conflictingShard, 'incident-runbook')

  const negConflict = detectOntologyConflict(
    'Never drain PgBouncer pool before promoting EU-West Postgres standby.',
    existing
  )
  assert.equal(negConflict.consistent, false)

  const clean = detectOntologyConflict(
    'Redis Sentinel quorum uses 3 nodes in eu-central-1.',
    existing
  )
  assert.equal(clean.consistent, true)
})

test('buildAutomatonTrace and buildDerivationSteps enforce causal closure', () => {
  const trace = buildAutomatonTrace({
    grounded: true,
    clearanceLabel: 'Confidential',
    spvStrict: true,
    citationsCount: 2,
    proofMode: 'derivation',
    blockHeight: 894127
  })
  assert.equal(trace[0].state, 'q0_init')
  assert.equal(trace[trace.length - 1].state, 'q_accept')

  const steps = buildDerivationSteps(
    'Drain PgBouncer 15s and page SRE over 300s.',
    [
      { index: 1, shard: 'incident-runbook', seq: 1, blockHeight: 894125, snippet: 'Drain PgBouncer 15s' },
      { index: 2, shard: 'incident-runbook', seq: 2, blockHeight: 894126, snippet: 'Page SRE over 300s' }
    ],
    894127
  )
  assert.equal(steps.length, 3)
  assert.equal(steps.every((s) => s.causalClosed), true)
})

test('projectFragmentsAtBlock restores retracted memories when scrubbing before retraction height', () => {
  const frags: FeedFragment[] = [
    {
      shard: 'refund-policy',
      seq: 1,
      hdp: 'h1',
      text: 'Approved $500 refund.',
      level: 0,
      batchN: 1,
      blockHeight: 894120,
      createdAt: 1000,
      retracted: true,
      retractedAtBlock: 894128
    },
    {
      shard: 'security-ops',
      seq: 1,
      hdp: 'h2',
      text: 'Project Hyperion cutover.',
      level: 50,
      batchN: 2,
      blockHeight: 894127,
      createdAt: 2000
    }
  ]

  const at894125 = projectFragmentsAtBlock(frags, 894125)
  assert.equal(at894125.length, 1)
  assert.equal(at894125[0].shard, 'refund-policy')
  assert.equal(at894125[0].retracted, false)

  const at894129 = projectFragmentsAtBlock(frags, 894129)
  assert.equal(at894129.length, 2)
  assert.equal(at894129[0].retracted, true)
})

test('builder safety presets and modality labels stay aligned for developer UX', () => {
  assert.equal(BUILDER_PRESETS.length, 3)
  assert.equal(getBuilderPreset('secret_safe').piiScrubMode, 'block')
  assert.equal(
    detectBuilderPreset({ piiScrubMode: 'redact', requireAnchored: false, strictGroundedProxy: false, complianceMode: false }),
    'standard'
  )
  assert.equal(
    detectBuilderPreset({ piiScrubMode: 'block', requireAnchored: true, strictGroundedProxy: true, complianceMode: false }),
    'secret_safe'
  )
  assert.equal(
    detectBuilderPreset({ piiScrubMode: 'redact', requireAnchored: false, strictGroundedProxy: false, complianceMode: true }),
    'strict_audit'
  )
  assert.equal(modalityLabel('hypothesis'), 'Draft')
  assert.equal(modalityLabel('obligation'), 'Rule')
  assert.equal(modalityLabel('fact'), 'Fact')
})
