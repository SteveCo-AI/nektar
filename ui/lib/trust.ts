import type { FragmentClaim, VerifyReceiptPayload } from './types'

export type ClearanceTierId = 'public' | 'internal' | 'confidential' | 'restricted'

export interface ClearanceTier {
  id: ClearanceTierId
  label: string
  level: number
  minLevel: number
  maxLevel: number
  description: string
}

export const CLEARANCE_TIERS: readonly ClearanceTier[] = [
  {
    id: 'public',
    label: 'Public',
    level: 0,
    minLevel: 0,
    maxLevel: 19,
    description: 'Readable by any connected agent or shared verifier'
  },
  {
    id: 'internal',
    label: 'Local',
    level: 25,
    minLevel: 20,
    maxLevel: 49,
    description: 'Encrypted on disk · shared across your local agents'
  },
  {
    id: 'confidential',
    label: 'Private',
    level: 50,
    minLevel: 50,
    maxLevel: 79,
    description: 'Encrypted · hidden from low-trust tools and public search'
  },
  {
    id: 'restricted',
    label: 'Secret',
    level: 80,
    minLevel: 80,
    maxLevel: 100,
    description: 'Locked vault · never exposed without explicit unlock'
  }
] as const

export function clearanceTierForLevel(level?: number): ClearanceTier {
  const n = typeof level === 'number' && Number.isFinite(level) ? Math.max(0, Math.min(100, Math.round(level))) : 0
  for (const tier of CLEARANCE_TIERS) {
    if (n >= tier.minLevel && n <= tier.maxLevel) return tier
  }
  return CLEARANCE_TIERS[0]
}

export interface AtomicClaimSlice {
  index: number
  text: string
  startOffset: number
  endOffset: number
}

/**
 * Splits prose into deterministic atomic sentence-level claims while preserving
 * decimal versions (v2.3), currency ($500.00), and identifiers (#4821).
 */
export function splitIntoAtomicClaims(rawText: string): AtomicClaimSlice[] {
  const text = (rawText || '').trim()
  if (!text) return []

  const slices: AtomicClaimSlice[] = []
  let start = 0
  let i = 0

  while (i < text.length) {
    const ch = text[i]
    const isLineBreak = ch === '\n'
    const isTerminator = ch === '.' || ch === '!' || ch === '?' || ch === ';'

    if (isLineBreak) {
      const seg = text.slice(start, i).trim()
      if (seg) {
        const leading = text.slice(start, i).indexOf(seg)
        slices.push({
          index: slices.length,
          text: seg,
          startOffset: start + Math.max(0, leading),
          endOffset: start + Math.max(0, leading) + seg.length
        })
      }
      start = i + 1
      i += 1
      continue
    }

    if (isTerminator) {
      const prev = i > 0 ? text[i - 1] : ''
      const next = i + 1 < text.length ? text[i + 1] : ''
      // Avoid splitting decimal numbers / version tags like v2.3 or 12.5
      if (ch === '.' && /\d/.test(prev) && /\d/.test(next)) {
        i += 1
        continue
      }
      // Split if followed by whitespace or end of string
      if (next === '' || /\s/.test(next)) {
        const rawEnd = i + 1
        const seg = text.slice(start, rawEnd).trim()
        if (seg) {
          const leading = text.slice(start, rawEnd).indexOf(seg)
          slices.push({
            index: slices.length,
            text: seg,
            startOffset: start + Math.max(0, leading),
            endOffset: start + Math.max(0, leading) + seg.length
          })
        }
        start = rawEnd
        while (start < text.length && /\s/.test(text[start])) start += 1
        i = start
        continue
      }
    }

    i += 1
  }

  if (start < text.length) {
    const seg = text.slice(start).trim()
    if (seg) {
      const leading = text.slice(start).indexOf(seg)
      slices.push({
        index: slices.length,
        text: seg,
        startOffset: start + Math.max(0, leading),
        endOffset: start + Math.max(0, leading) + seg.length
      })
    }
  }

  return slices
}

/**
 * Computes active claim projection text for a fragment so superseded or
 * contradicted claims are omitted from grounded recall.
 */
export function projectActiveClaimsText(claims: FragmentClaim[] | undefined, fallbackText: string): string {
  if (!claims || claims.length === 0) return fallbackText.trim()
  const active = claims.filter((c) => c.active).map((c) => c.text.trim()).filter(Boolean)
  return active.join(' ')
}

type TrustCheckStatus = 'pass' | 'warn' | 'fail'

export interface TrustCheckItem {
  id: 'log' | 'author' | 'claims' | 'clearance'
  title: string
  status: TrustCheckStatus
  summary: string
}

/**
 * Translates cryptographic receipt verification fields into 4 plain-English checks
 * without exposing raw protocol acronyms in the primary user surface.
 */
export function evaluateFourPointTrust(payload: VerifyReceiptPayload): TrustCheckItem[] {
  const trust = payload.trustReport
  const sources = payload.sources ?? []
  const isRed = payload.verdict === 'red' || payload.ok === false
  const minedCount = payload.citationsMined ?? sources.filter((s) => Boolean(s.anchorTxid || s.settled)).length
  const totalSources = payload.citationsChecked ?? sources.length
  const allSealed = totalSources > 0 && minedCount >= totalSources

  // 1. Unaltered since saved
  let logStatus: TrustCheckStatus = 'pass'
  let logSummary = 'Saved on-chain in an append-only log with nothing altered or removed.'
  if (isRed && trust?.rfc9162Verified === false) {
    logStatus = 'fail'
    logSummary = 'Integrity check failed. This memory could not be verified.'
  } else if (isRed) {
    logStatus = 'fail'
    logSummary = payload.reason || 'Cryptographic integrity check failed.'
  } else if (!allSealed) {
    logStatus = 'warn'
    logSummary =
      minedCount > 0
        ? `${minedCount} of ${totalSources} memories sealed on-chain; remaining signed locally.`
        : 'Signed locally and intact; waiting for next blockchain seal.'
  } else if (trust?.rfc9162LogSize) {
    const blk = trust.consensusBlockHeight ? ` · Block #${trust.consensusBlockHeight.toLocaleString()}` : ''
    logSummary = `Unchanged since saved on-chain (log #${trust.rfc9162LogSize}${blk}).`
  }

  // 2. Signed by valid key
  let authorStatus: TrustCheckStatus = 'pass'
  let authorSummary = 'Signed with a valid node key at creation time.'
  const keyStatus = trust?.keyStatus ?? (isRed ? 'invalid' : 'valid')
  const quorumSuffix = trust?.quorumLabel ? ` · ${trust.quorumLabel}` : ''
  if (keyStatus === 'revoked' || keyStatus === 'invalid') {
    authorStatus = 'fail'
    authorSummary =
      keyStatus === 'revoked'
        ? `Signing key (Epoch #${trust?.keyEpoch ?? '?'}) was revoked. Proof rejected.`
        : 'Author signature could not be verified.'
  } else if (keyStatus === 'rotated_valid') {
    authorStatus = 'pass'
    authorSummary = `Signed under key Epoch #${trust?.keyEpoch ?? 1} before rotation; chain intact${quorumSuffix}.`
  } else if (trust?.keyEpoch) {
    authorSummary = `Signed by active node key (Epoch #${trust.keyEpoch})${quorumSuffix}.`
  }

  // 3. Sources still current
  const superseded = trust?.supersededClaimsCount ?? 0
  const contradicted = trust?.contradictedClaimsCount ?? 0
  let claimsStatus: TrustCheckStatus = 'pass'
  const asOfTag = trust?.verifiedAsOfBlock ? ` as of Block #${trust.verifiedAsOfBlock.toLocaleString()}` : ''
  let claimsSummary =
    totalSources > 0
      ? `All cited notes are still current${asOfTag} (${totalSources} ${totalSources === 1 ? 'memory' : 'memories'}).`
      : 'No active factual claims verified.'
  if (totalSources === 0 && payload.kind !== 'box') {
    claimsStatus = 'fail'
  } else if (contradicted > 0 && !trust?.verifiedAsOfBlock) {
    claimsStatus = 'warn'
    claimsSummary = `${contradicted} cited ${contradicted === 1 ? 'note has' : 'notes have'} since been contradicted${superseded > 0 ? ` and ${superseded} updated` : ''}.`
  } else if (superseded > 0 && !trust?.verifiedAsOfBlock) {
    claimsStatus = 'warn'
    claimsSummary = `${superseded} cited ${superseded === 1 ? 'note has' : 'notes have'} been updated since this answer was issued.`
  } else if ((trust?.premiseAncestorsVerified ?? payload.premiseAncestorsVerified ?? 0) > 0) {
    const anc = trust?.premiseAncestorsVerified ?? payload.premiseAncestorsVerified ?? 0
    claimsSummary = `All cited notes are current${asOfTag} with full lineage verified across ${anc} source ${anc === 1 ? 'note' : 'notes'}.`
  }

  // 4. Privacy locks respected
  let clearanceStatus: TrustCheckStatus = 'pass'
  const reqTier = clearanceTierForLevel(trust?.clearanceRequired ?? 0)
  const invalidEncoding = Boolean(isRed && payload.reason && /invalid receipt|encoding|malformed|decode/i.test(payload.reason))
  let clearanceSummary =
    trust?.proofMode === 'zk_private' || trust?.zkClearanceHidden
      ? 'Private ZK proof verified with exact visibility lock hidden.'
      : `All cited memories stay within ${reqTier.label} visibility.`
  if (invalidEncoding) {
    clearanceStatus = 'fail'
    clearanceSummary = 'Receipt could not be decoded; privacy lock check skipped.'
  } else if (trust?.clearanceSatisfied === false) {
    clearanceStatus = 'fail'
    clearanceSummary = `Blocked: references ${reqTier.label} memory above caller access.`
  } else if (payload.zkAttestation && !payload.zkAttestation.policyAllowed) {
    clearanceStatus = 'fail'
    clearanceSummary = payload.zkAttestation.policyNote || 'Blocked by local safety rule.'
  }

  return [
    { id: 'log', title: 'Unchanged since saved', status: logStatus, summary: logSummary },
    { id: 'author', title: 'Signed by valid key', status: authorStatus, summary: authorSummary },
    { id: 'claims', title: 'Sources still current', status: claimsStatus, summary: claimsSummary },
    { id: 'clearance', title: 'Privacy locks respected', status: clearanceStatus, summary: clearanceSummary }
  ]
}
