import { evaluateCedarPolicy, type CedarEvaluationContext, type CedarPolicyConfig } from './cedar.ts'
import type { CitedSource, FeedFragment, MemoryModality } from './types.ts'

export type JurisdictionId = 'global' | 'eu_gdpr' | 'ch_finma' | 'us_soc2'

export type BuilderPresetId = 'standard' | 'secret_safe' | 'strict_audit'

export interface BuilderSafetyPreset {
  id: BuilderPresetId
  label: string
  summary: string
  piiScrubMode: 'redact' | 'block'
  requireAnchored: boolean
  deterministicRetrieval: boolean
  strictGroundedProxy: boolean
  maxPerDeal: number
  maxPerDay: number
  enableComplianceMode: boolean
}

export const BUILDER_PRESETS: readonly BuilderSafetyPreset[] = [
  {
    id: 'standard',
    label: 'Standard',
    summary: 'Auto-redacts secrets, keeps fast local recall, and caps pack spend at 250 sats.',
    piiScrubMode: 'redact',
    requireAnchored: false,
    deterministicRetrieval: true,
    strictGroundedProxy: false,
    maxPerDeal: 250,
    maxPerDay: 5000,
    enableComplianceMode: false
  },
  {
    id: 'secret_safe',
    label: 'Secret-Safe',
    summary: 'Hard-blocks API keys and PII from leaving your node, requires sealed packs, and pins retrieval.',
    piiScrubMode: 'block',
    requireAnchored: true,
    deterministicRetrieval: true,
    strictGroundedProxy: true,
    maxPerDeal: 250,
    maxPerDay: 2500,
    enableComplianceMode: false
  },
  {
    id: 'strict_audit',
    label: 'Strict Audit',
    summary: 'Enables compliance packs, strict grounded proxy, sealed-only rules, and full crypto inspector.',
    piiScrubMode: 'block',
    requireAnchored: true,
    deterministicRetrieval: true,
    strictGroundedProxy: true,
    maxPerDeal: 250,
    maxPerDay: 2500,
    enableComplianceMode: true
  }
] as const

export function getBuilderPreset(id: BuilderPresetId): BuilderSafetyPreset {
  return BUILDER_PRESETS.find((p) => p.id === id) ?? BUILDER_PRESETS[0]
}

export function detectBuilderPreset(opts: {
  piiScrubMode: 'redact' | 'block'
  requireAnchored: boolean
  strictGroundedProxy: boolean
  complianceMode: boolean
}): BuilderPresetId {
  if (opts.complianceMode) return 'strict_audit'
  if (opts.piiScrubMode === 'block' && opts.requireAnchored && opts.strictGroundedProxy) return 'secret_safe'
  return 'standard'
}

const COMPLIANCE_MODE_KEY = 'nektar.complianceMode'

export function readComplianceMode(): boolean {
  if (typeof window === 'undefined') return false
  try {
    return window.localStorage.getItem(COMPLIANCE_MODE_KEY) === '1'
  } catch {
    return false
  }
}

export function writeComplianceMode(enabled: boolean): void {
  if (typeof window === 'undefined') return
  try {
    window.localStorage.setItem(COMPLIANCE_MODE_KEY, enabled ? '1' : '0')
  } catch {}
}

export interface JurisdictionRulePack {
  id: JurisdictionId
  label: string
  region: string
  summary: string
  requireSettledSpv: boolean
  minKeyEpoch: number
  requireQuorum: boolean
  maxExternalClearance: number
}

export const JURISDICTION_PACKS: readonly JurisdictionRulePack[] = [
  {
    id: 'global',
    label: 'Global Baseline',
    region: 'Default',
    summary: 'Standard Cedar caps, signed provenance, and SPV checks',
    requireSettledSpv: false,
    minKeyEpoch: 1,
    requireQuorum: false,
    maxExternalClearance: 50
  },
  {
    id: 'eu_gdpr',
    label: 'EU-GDPR',
    region: 'European Union',
    summary: 'Strict PII scrubbing, non-destructive retract + GDPR shred audit, max Internal export',
    requireSettledSpv: true,
    minKeyEpoch: 2,
    requireQuorum: false,
    maxExternalClearance: 25
  },
  {
    id: 'ch_finma',
    label: 'CH-FINMA',
    region: 'Switzerland',
    summary: 'Requires settled on-chain SPV, key Epoch >= #3, and 2-of-3 quorum for high-value deals',
    requireSettledSpv: true,
    minKeyEpoch: 3,
    requireQuorum: true,
    maxExternalClearance: 25
  },
  {
    id: 'us_soc2',
    label: 'US-SOC2',
    region: 'United States',
    summary: 'Mandatory append-only access audit, settled SPV anchors, and epoch rotation <= 30d',
    requireSettledSpv: true,
    minKeyEpoch: 2,
    requireQuorum: false,
    maxExternalClearance: 50
  }
] as const

export interface PolicyDagConflict {
  id: string
  ruleA: string
  ruleB: string
  severity: 'warn' | 'error'
  message: string
}

export interface GovernanceRuntimeConfig {
  activeJurisdictions: JurisdictionId[]
  deprecationHorizonDays: number
  quorumRequired: number
  quorumTotal: number
  quorumCoSigners: string[]
  recursiveZkRoot: string
  privateZkDefault: boolean
  pinnedSnapshotRoot: string
  pinnedEmbedderId: string
  deterministicRetrieval: boolean
  strictGroundedProxy: boolean
  combinedPolicyHash: string
}

export interface GovernanceGateContext extends CedarEvaluationContext {
  offerJurisdiction?: JurisdictionId
  offerClearance?: number
  offerKeyEpoch?: number
  offerQuorumSigned?: boolean
  usePrivateZk?: boolean
}

export interface GovernanceGateDecision {
  decision: 'ALLOW' | 'DENY'
  cedarOk: boolean
  policyDagOk: boolean
  jurisdictionOk: boolean
  combinedHash: string
  reasons: string[]
  violatedRules: string[]
  conflicts: PolicyDagConflict[]
}

export function getJurisdictionPack(id: string): JurisdictionRulePack {
  return JURISDICTION_PACKS.find((p) => p.id === id) ?? JURISDICTION_PACKS[0]
}

export function computeCombinedPolicyHash(
  cedarHash: string,
  jurisdictions: JurisdictionId[],
  deprecationDays: number,
  quorumRequired: number
): string {
  const input = `${cedarHash || 'cedar-default'}|${[...jurisdictions].sort().join(',')}|d=${deprecationDays}|q=${quorumRequired}`
  // Deterministic 16-hex-char fingerprint suitable for browser & server without crypto dependency
  let h1 = 0x811c9dc5
  let h2 = 0x9e3779b9
  for (let i = 0; i < input.length; i += 1) {
    const ch = input.charCodeAt(i)
    h1 ^= ch
    h1 = Math.imul(h1, 0x01000193) >>> 0
    h2 ^= (ch + i) & 0xff
    h2 = Math.imul(h2, 0x85ebca6b) >>> 0
  }
  return `dag:${h1.toString(16).padStart(8, '0')}${h2.toString(16).padStart(8, '0')}`
}

export function detectPolicyConflicts(
  cedar: CedarPolicyConfig,
  gov: Pick<GovernanceRuntimeConfig, 'activeJurisdictions' | 'deprecationHorizonDays' | 'quorumRequired' | 'quorumTotal'>
): PolicyDagConflict[] {
  const conflicts: PolicyDagConflict[] = []
  const packs = gov.activeJurisdictions.map(getJurisdictionPack)

  const strictSpvPack = packs.find((p) => p.requireSettledSpv)
  if (strictSpvPack && !cedar.requireAnchored) {
    conflicts.push({
      id: `conflict-spv-${strictSpvPack.id}`,
      ruleA: `${strictSpvPack.label} (Settled SPV mandatory)`,
      ruleB: 'Cedar (Allow unsealed offers)',
      severity: 'error',
      message: `${strictSpvPack.label} forbids unsealed offers while Cedar requireAnchored is disabled.`
    })
  }

  if (packs.some((p) => p.id === 'eu_gdpr') && cedar.piiScrubMode !== 'block') {
    conflicts.push({
      id: 'conflict-gdpr-pii',
      ruleA: 'EU-GDPR (Strict PII isolation)',
      ruleB: `Cedar PII mode (${cedar.piiScrubMode})`,
      severity: 'warn',
      message: 'EU-GDPR recommends strict block mode for PII scrubbing instead of auto-redact.'
    })
  }

  if (packs.some((p) => p.id === 'us_soc2') && gov.deprecationHorizonDays > 30) {
    conflicts.push({
      id: 'conflict-soc2-horizon',
      ruleA: 'US-SOC2 (<= 30d key horizon)',
      ruleB: `Key deprecation horizon (${gov.deprecationHorizonDays}d)`,
      severity: 'warn',
      message: `US-SOC2 requires key epoch horizon <= 30 days (currently ${gov.deprecationHorizonDays} days).`
    })
  }

  if (packs.some((p) => p.requireQuorum) && gov.quorumRequired < 2) {
    conflicts.push({
      id: 'conflict-finma-quorum',
      ruleA: 'CH-FINMA (2-of-N quorum)',
      ruleB: `Signing quorum (${gov.quorumRequired}-of-${gov.quorumTotal})`,
      severity: 'error',
      message: 'CH-FINMA requires at least 2-of-N co-signers for high-value settlements.'
    })
  }

  return conflicts
}

export function evaluateGovernanceGate(
  cedar: CedarPolicyConfig,
  gov: GovernanceRuntimeConfig,
  ctx: GovernanceGateContext
): GovernanceGateDecision {
  const cedarDec = evaluateCedarPolicy(cedar, ctx)
  const conflicts = detectPolicyConflicts(cedar, gov)
  const dagReasons: string[] = []
  const dagViolated: string[] = []
  const jurReasons: string[] = []
  const jurViolated: string[] = []

  const activePacks = gov.activeJurisdictions.map(getJurisdictionPack)
  const minEpoch = Math.max(...activePacks.map((p) => p.minKeyEpoch), 1)
  const requireSettled = activePacks.some((p) => p.requireSettledSpv)
  const requireQuorum = activePacks.some((p) => p.requireQuorum)

  if (requireSettled && ctx.sealed === false) {
    jurViolated.push('policydag-settled-spv')
    jurReasons.push('Jurisdiction rule requires settled on-chain SPV before settlement')
  }

  if (typeof ctx.offerKeyEpoch === 'number' && ctx.offerKeyEpoch < minEpoch) {
    dagViolated.push('policydag-min-epoch')
    dagReasons.push(`Offer signed on Epoch #${ctx.offerKeyEpoch}; active PolicyDAG requires Epoch >= #${minEpoch}`)
  }

  if (requireQuorum && ctx.priceSats >= 200 && ctx.offerQuorumSigned === false) {
    jurViolated.push('policydag-quorum-required')
    jurReasons.push('CH-FINMA requires multi-party quorum signature for deals >= 200 sats')
  }

  const jurs = Array.isArray(gov.activeJurisdictions) ? gov.activeJurisdictions : []
  if (
    ctx.offerJurisdiction &&
    ctx.offerJurisdiction !== 'global' &&
    !jurs.includes('global') &&
    !jurs.includes(ctx.offerJurisdiction)
  ) {
    jurViolated.push('policydag-jurisdiction-mismatch')
    jurReasons.push(`Offer jurisdiction ${getJurisdictionPack(ctx.offerJurisdiction).label} is outside active scopes`)
  }

  const combinedHash = computeCombinedPolicyHash(
    cedarDec.policyHash || cedar.policyHash || '',
    gov.activeJurisdictions,
    gov.deprecationHorizonDays,
    gov.quorumRequired
  )

  const cedarOk = cedarDec.decision === 'ALLOW'
  const policyDagOk = dagViolated.length === 0
  const jurisdictionOk = jurViolated.length === 0
  const reasons = [...cedarDec.reasons, ...dagReasons, ...jurReasons]
  const violatedRules = Array.from(new Set([...cedarDec.violatedRules, ...dagViolated, ...jurViolated]))

  return {
    decision: cedarOk && policyDagOk && jurisdictionOk ? 'ALLOW' : 'DENY',
    cedarOk,
    policyDagOk,
    jurisdictionOk,
    combinedHash,
    reasons,
    violatedRules,
    conflicts
  }
}

export interface OntologyConflictCheck {
  consistent: boolean
  conflictingShard?: string
  conflictingSeq?: number
  conflictingText?: string
  reason?: string
}

function extractSubjectTokens(text: string): Set<string> {
  const stop = new Set([
    'the', 'and', 'for', 'with', 'that', 'this', 'from', 'into', 'before', 'after',
    'under', 'when', 'where', 'what', 'must', 'should', 'every', 'requires', 'within',
    'never', 'not', 'only', 'also', 'than', 'then', 'over', 'above', 'below', 'all'
  ])
  const matches = (text || '').toLowerCase().match(/[a-z0-9#$-]{3,}/g) ?? []
  return new Set(matches.filter((w) => !stop.has(w) && !/^\d+$/.test(w)))
}

function extractQuantities(text: string): string[] {
  return (text || '').match(/(\$?\d+(?:\.\d+)?\s*(?:s|sec|seconds|m|min|minutes|h|hours|d|days|mb|gb|%|sats)?|20\d\d-q[1-4])/gi) ?? []
}

/**
 * Deterministic TBox/OWL-2-RL pre-commit consistency check against active memories.
 * Flags direct numeric/schedule contradictions or explicit negation conflicts before commit.
 */
export function detectOntologyConflict(
  candidateText: string,
  existingFragments: Array<{ shard: string; seq: number; text: string; retracted?: boolean }>
): OntologyConflictCheck {
  const cand = (candidateText || '').trim()
  if (cand.length < 10) return { consistent: true }

  const candTokens = extractSubjectTokens(cand)
  if (candTokens.size < 2) return { consistent: true }
  const candNeg = /\b(never|do not|don't|forbid|prohibit|disabled|no longer|not approved|denied)\b/i.test(cand)
  const candQuants = extractQuantities(cand).map((q) => q.toLowerCase().replace(/\s+/g, ''))

  for (const frag of existingFragments) {
    if (frag.retracted) continue
    const fTokens = extractSubjectTokens(frag.text)
    let overlap = 0
    for (const tok of candTokens) {
      if (fTokens.has(tok)) overlap += 1
    }
    if (overlap < 2) continue

    const fNeg = /\b(never|do not|don't|forbid|prohibit|disabled|no longer|not approved|denied)\b/i.test(frag.text)
    if (candNeg !== fNeg && overlap >= 3) {
      return {
        consistent: false,
        conflictingShard: frag.shard,
        conflictingSeq: frag.seq,
        conflictingText: frag.text,
        reason: `Contradicts active memory ${frag.shard}#${frag.seq}. Update the existing note or save as Draft.`
      }
    }

    const fQuants = extractQuantities(frag.text).map((q) => q.toLowerCase().replace(/\s+/g, ''))
    if (candQuants.length > 0 && fQuants.length > 0 && overlap >= 2) {
      const differing = candQuants.find((cq) => !fQuants.includes(cq))
      const unitMatches =
        differing &&
        fQuants.some((fq) => {
          const cu = differing.replace(/[\d.$]/g, '')
          const fu = fq.replace(/[\d.$]/g, '')
          return (cu && cu === fu) || (differing.startsWith('$') && fq.startsWith('$')) || (differing.includes('-q') && fq.includes('-q'))
        })
      if (differing && unitMatches) {
        return {
          consistent: false,
          conflictingShard: frag.shard,
          conflictingSeq: frag.seq,
          conflictingText: frag.text,
          reason: `Conflicts with ${frag.shard}#${frag.seq} (${differing}). Update the existing note or save as Draft.`
        }
      }
    }
  }

  return { consistent: true }
}

export interface AutomatonStep {
  state: 'q0_init' | 'q1_recall' | 'q2_policy' | 'q3_derive' | 'q_accept' | 'q_reject'
  label: string
  status: 'done' | 'active' | 'rejected'
  detail: string
  blockHeight?: number
}

export function buildAutomatonTrace(opts: {
  grounded: boolean
  clearanceLabel: string
  spvStrict: boolean
  citationsCount: number
  proofMode?: 'exact' | 'derivation' | 'zk_private'
  blockHeight?: number
}): AutomatonStep[] {
  const proofDesc =
    opts.proofMode === 'zk_private'
      ? 'Private ZK circuit · clearance hidden'
      : opts.proofMode === 'derivation'
        ? 'Mangle OWL 2 RL derivation'
        : 'Exact canonical citation check'

  return [
    {
      state: 'q0_init',
      label: 'q₀ Init',
      status: 'done',
      detail: `Caller ${opts.clearanceLabel} · ${opts.spvStrict ? 'Settled SPV' : 'Drafts allowed'}`
    },
    {
      state: 'q1_recall',
      label: 'q₁ Recall',
      status: 'done',
      detail: `${opts.citationsCount} eligible ${opts.citationsCount === 1 ? 'memory' : 'memories'}`
    },
    {
      state: 'q2_policy',
      label: 'q₂ Policy',
      status: 'done',
      detail: 'Cedar ∧ PolicyDAG ∧ Clearance'
    },
    {
      state: 'q3_derive',
      label: 'q₃ Verify',
      status: 'done',
      detail: proofDesc,
      blockHeight: opts.blockHeight
    },
    opts.grounded
      ? {
          state: 'q_accept',
          label: 'q_accept',
          status: 'done',
          detail: 'Receipt committed to Decision Chain',
          blockHeight: opts.blockHeight
        }
      : {
          state: 'q_reject',
          label: 'q_reject',
          status: 'rejected',
          detail: 'Fail-closed · ungrounded output'
        }
  ]
}

export interface DerivationStepView {
  step: number
  rule: string
  premiseRef: string
  premiseBlock?: number
  conclusion: string
  causalClosed: boolean
}

export function buildDerivationSteps(
  answer: string,
  sources: CitedSource[],
  conclusionBlock?: number
): DerivationStepView[] {
  if (!sources.length) return []
  const tipBlock = conclusionBlock ?? Math.max(...sources.map((s) => s.blockHeight ?? 894127), 894127)
  const steps: DerivationStepView[] = sources.map((src, idx) => {
    const pBlock = src.blockHeight ?? 894125
    return {
      step: idx + 1,
      rule: idx === 0 ? 'owl2rl:anchored_premise' : 'mangle:conjunctive_join',
      premiseRef: `${src.shard}#${src.seq}`,
      premiseBlock: pBlock,
      conclusion: (src.matchedQuote || src.snippet || answer).slice(0, 120),
      causalClosed: pBlock <= tipBlock
    }
  })

  if (sources.length > 1) {
    steps.push({
      step: steps.length + 1,
      rule: 'mangle:grounded_entailment (τ_premise ≤ τ_conclusion)',
      premiseRef: sources.map((s) => `${s.shard}#${s.seq}`).join(' ∧ '),
      premiseBlock: tipBlock,
      conclusion: answer.slice(0, 140),
      causalClosed: steps.every((s) => s.causalClosed)
    })
  }
  return steps
}

export function modalityLabel(modality?: MemoryModality): string {
  if (modality === 'hypothesis') return 'Draft'
  if (modality === 'obligation') return 'Rule'
  return 'Fact'
}

/**
 * Pure Time-Travel projection: returns fragments visible as of a given block height.
 * Fragments retracted AFTER `atBlock` still appear active at `atBlock`.
 */
export function projectFragmentsAtBlock(
  fragments: FeedFragment[],
  atBlock: number | null
): FeedFragment[] {
  if (!atBlock) return fragments
  return fragments
    .filter((f) => {
      const createdBlock = f.blockHeight ?? Number.MAX_SAFE_INTEGER
      return createdBlock <= atBlock
    })
    .map((f) => {
      if (f.retracted && typeof f.retractedAtBlock === 'number' && f.retractedAtBlock > atBlock) {
        return { ...f, retracted: false }
      }
      return f
    })
}
