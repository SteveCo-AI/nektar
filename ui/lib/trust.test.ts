import assert from 'node:assert/strict'
import test from 'node:test'
import {
  clearanceTierForLevel,
  evaluateFourPointTrust,
  projectActiveClaimsText,
  splitIntoAtomicClaims
} from './trust.ts'

test('clearanceTierForLevel maps numeric levels to human tiers', () => {
  assert.equal(clearanceTierForLevel(0).id, 'public')
  assert.equal(clearanceTierForLevel(15).id, 'public')
  assert.equal(clearanceTierForLevel(25).id, 'internal')
  assert.equal(clearanceTierForLevel(50).id, 'confidential')
  assert.equal(clearanceTierForLevel(85).id, 'restricted')
})

test('splitIntoAtomicClaims splits multi-sentence text without breaking decimals or versions', () => {
  const text =
    'Customer #4821 approved for $500.00 refund under SLA policy v2.3. Payout settles within 48h! Escalate disputes to SRE.'
  const claims = splitIntoAtomicClaims(text)
  assert.equal(claims.length, 3)
  assert.equal(claims[0].text, 'Customer #4821 approved for $500.00 refund under SLA policy v2.3.')
  assert.equal(claims[1].text, 'Payout settles within 48h!')
  assert.equal(claims[2].text, 'Escalate disputes to SRE.')
})

test('projectActiveClaimsText omits superseded and contradicted claims', () => {
  const out = projectActiveClaimsText(
    [
      { index: 0, text: 'Old 10s drain window.', claimHash: 'a', active: false, supersededBy: 'claim#1' },
      { index: 1, text: 'Drain PgBouncer for 15s.', claimHash: 'b', active: true },
      { index: 2, text: 'Skip health check.', claimHash: 'c', active: false, contradicted: 'unsafe' }
    ],
    'fallback'
  )
  assert.equal(out, 'Drain PgBouncer for 15s.')
})

test('evaluateFourPointTrust produces clear 4-point verdicts for sealed, superseded, and revoked proofs', () => {
  const sealed = evaluateFourPointTrust({
    ok: true,
    verdict: 'green',
    citationsChecked: 2,
    citationsMined: 2,
    trustReport: {
      rfc9162Verified: true,
      rfc9162LogSize: 12,
      keyEpoch: 3,
      keyStatus: 'valid',
      activeClaimsCount: 2,
      supersededClaimsCount: 0,
      contradictedClaimsCount: 0,
      clearanceRequired: 25,
      clearanceSatisfied: true
    }
  })
  assert.equal(sealed.length, 4)
  assert.ok(sealed.every((c) => c.status === 'pass'))
  assert.match(sealed[0].summary, /checkpoint #12/)
  assert.match(sealed[3].summary, /Internal clearance/)

  const staleAndRevoked = evaluateFourPointTrust({
    ok: false,
    verdict: 'red',
    citationsChecked: 1,
    citationsMined: 1,
    trustReport: {
      rfc9162Verified: true,
      keyEpoch: 2,
      keyStatus: 'revoked',
      activeClaimsCount: 0,
      supersededClaimsCount: 1,
      contradictedClaimsCount: 1,
      clearanceRequired: 50,
      clearanceSatisfied: false
    }
  })
  assert.equal(staleAndRevoked.find((c) => c.id === 'author')?.status, 'fail')
  assert.equal(staleAndRevoked.find((c) => c.id === 'claims')?.status, 'warn')
  assert.equal(staleAndRevoked.find((c) => c.id === 'clearance')?.status, 'fail')
})
