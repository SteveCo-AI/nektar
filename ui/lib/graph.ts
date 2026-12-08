import type {
  ClaimableMatch,
  DealFeedEntry,
  FeedFragment,
  PeerInfo,
  Receipt,
  RepoAnchorSummary,
  State
} from './types'
import { prettyMemoryName } from './format'

export interface SealRecord {
  key: string
  repo: string
  batchN: number
  txid: string
  settled: boolean
  blockHeight: number
  createdAt: number
  merkleRoot?: string
  prevRoot?: string
  count: number
  facts: FeedFragment[]
}

export interface NotebookMeta {
  id: string
  name: string
  count: number
  anchored: boolean
  updatedAt: number
  priceSats?: number
}

export interface CleanFactDisplay {
  title: string
  locked: boolean
  sealed: boolean
  broadcast: boolean
}

/**
 * Returns true for internal WASM Box / skill binary manifests stored in the `skills` shard.
 * Those live strictly once under Market -> Tools, never duplicated into human Memories.
 */
export function isInternalToolRecord(f: FeedFragment): boolean {
  const sh = (f.shard ?? '').toLowerCase()
  const raw = (f.text ?? '').trim()
  if (sh === 'skills' || sh.startsWith('skills/')) return true
  if (raw.includes('"nektar-skill')) return true
  if (/^\[file:skills\//i.test(raw) || /\.wasm(\.enc)?\b/i.test(raw)) return true
  return false
}

/**
 * Translates raw encryption placeholders and file pointers into clean, human-readable text.
 */
export function describeFact(f: FeedFragment): CleanFactDisplay {
  const raw = (f.text ?? '').trim()
  const isPlaceholder =
    raw === '' ||
    /^\[encrypted\b/i.test(raw) ||
    /^\[ciphertext\b/i.test(raw) ||
    /^\[sealed\b/i.test(raw)

  let title = raw
  if (isPlaceholder) {
    title = `Private memory in ${prettyMemoryName(f.shard)}`
  } else if (raw.startsWith('[file:')) {
    const match = raw.match(/^\[file:([^\s\]]+)/)
    if (match?.[1]) {
      const parts = match[1].split('/')
      title = `File: ${parts[parts.length - 1]}`
    }
  }

  return {
    title,
    locked: Boolean(f.encrypted) || isPlaceholder,
    sealed: Boolean(f.settled),
    broadcast: Boolean(f.anchorTxid) && !f.settled
  }
}

export function receiptKey(r: Receipt): string {
  return r.token || r.url || `${r.seq}-${r.at ?? 0}`
}

function sealKeyForFact(f: FeedFragment): string | null {
  if (!f.anchorTxid && !f.settled) return null
  return f.anchorTxid ? `tx:${f.anchorTxid}` : `${f.shard}#${f.batchN || 1}`
}

export function buildNotebooks(s: State): NotebookMeta[] {
  const map = new Map<string, NotebookMeta>()
  const priceByShard = new Map<string, number>()
  for (const m of s.market ?? []) {
    if (m.active && (m.priceSats ?? 0) > 0) priceByShard.set(m.shard, m.priceSats ?? 0)
  }
  for (const r of s.repos ?? []) {
    if (r.repo === 'skills' || r.repo.startsWith('skills/')) continue
    map.set(r.repo, {
      id: r.repo,
      name: prettyMemoryName(r.repo),
      count: Math.max(r.fragmentCount || 0, r.commitCount || 0),
      anchored: (r.anchorCount || 0) > 0,
      updatedAt: r.updatedAt || 0,
      priceSats: priceByShard.get(r.repo)
    })
  }
  for (const f of s.feed ?? []) {
    if (isInternalToolRecord(f)) continue
    const existing = map.get(f.shard)
    if (!existing) {
      map.set(f.shard, {
        id: f.shard,
        name: prettyMemoryName(f.shard),
        count: 1,
        anchored: Boolean(f.anchorTxid || f.settled),
        updatedAt: f.createdAt || 0,
        priceSats: priceByShard.get(f.shard)
      })
    } else {
      if (f.anchorTxid || f.settled) existing.anchored = true
      if ((f.createdAt || 0) > existing.updatedAt) existing.updatedAt = f.createdAt || 0
    }
  }
  return Array.from(map.values()).sort((a, b) => b.updatedAt - a.updatedAt)
}

export function buildSeals(s: State): SealRecord[] {
  const map = new Map<string, SealRecord>()

  for (const r of s.repos ?? []) {
    for (const a of (r.anchors ?? []) as RepoAnchorSummary[]) {
      const key = a.txid ? `tx:${a.txid}` : `${r.repo}#${a.n}`
      map.set(key, {
        key,
        repo: r.repo,
        batchN: a.n,
        txid: a.txid || '',
        settled: Boolean(a.settled),
        blockHeight: a.blockHeight || 0,
        createdAt: a.createdAt || r.updatedAt || 0,
        merkleRoot: a.R,
        prevRoot: a.Rp,
        count: Math.max(1, a.size || 0),
        facts: []
      })
    }
  }

  for (const f of s.feed ?? []) {
    const key = sealKeyForFact(f)
    if (!key) continue
    const existing = map.get(key)
    if (existing) {
      existing.facts.push(f)
      if (existing.facts.length > existing.count) existing.count = existing.facts.length
      if (f.blockHeight && !existing.blockHeight) existing.blockHeight = f.blockHeight
      if (f.settled) existing.settled = true
    } else {
      map.set(key, {
        key,
        repo: f.shard,
        batchN: f.batchN || 1,
        txid: f.anchorTxid || '',
        settled: Boolean(f.settled),
        blockHeight: f.blockHeight || 0,
        createdAt: f.createdAt || 0,
        count: 1,
        facts: [f]
      })
    }
  }

  return Array.from(map.values()).sort((a, b) => (b.createdAt || 0) - (a.createdAt || 0) || b.batchN - a.batchN)
}

export interface FactConnections {
  seal: SealRecord | null
  proofs: Receipt[]
  writtenBy: string | null
  recalledBy: string[]
  recallCount: number
  matches: ClaimableMatch[]
  listing: State['market'][number] | null
  deals: DealFeedEntry[]
  repoRecordCount: number
}

export function connectionsForFact(s: State, f: FeedFragment, seals: SealRecord[]): FactConnections {
  const sKey = sealKeyForFact(f)
  const seal = sKey ? seals.find((b) => b.key === sKey) ?? null : null
  const proofs = (s.receipts?.list ?? []).filter((r) => r.shards.includes(f.shard))

  const handoff = s.handoffs?.[f.shard]
  const agentsFromXray = new Set<string>()
  for (const ev of s.xray ?? []) {
    if (ev.shard === f.shard && ev.agent) agentsFromXray.add(ev.agent)
  }
  const recalledSet = new Set<string>(handoff?.recalledBy ?? [])
  for (const ag of agentsFromXray) {
    if (ag !== handoff?.writtenBy) recalledSet.add(ag)
  }

  const matches = (s.claimable ?? []).filter((c) => c.matchShard === f.shard && (c.matchSeq === 0 || c.matchSeq === f.seq))
  const listing = (s.market ?? []).find((m) => m.shard === f.shard) ?? null
  const deals = (s.automation?.deals ?? []).filter((d) => d.shard === f.shard)
  const repo = (s.repos ?? []).find((r) => r.repo === f.shard)

  return {
    seal,
    proofs,
    writtenBy: handoff?.writtenBy || null,
    recalledBy: Array.from(recalledSet),
    recallCount: handoff?.recallCount ?? 0,
    matches,
    listing,
    deals,
    repoRecordCount: Math.max(repo?.fragmentCount ?? 0, listing?.records ?? 0, 1)
  }
}

export function proofsForSeal(s: State, seal: SealRecord): Receipt[] {
  const shards = new Set<string>([seal.repo])
  for (const f of seal.facts) shards.add(f.shard)
  return (s.receipts?.list ?? []).filter((r) => r.shards.some((sh) => shards.has(sh)))
}

export function sealsForProof(s: State, r: Receipt, seals: SealRecord[]): SealRecord[] {
  const set = new Set(r.shards)
  return seals.filter((b) => set.has(b.repo) || b.facts.some((f) => set.has(f.shard))).slice(0, 4)
}

export function trustLabelForPeer(s: State, pubHex?: string): { label: string; tone: 'ok' | 'amber' | 'bad' } {
  const p = (pubHex ?? '').trim().toLowerCase()
  const rep = s.reputation
  if (!p || !rep) return { label: 'New peer', tone: 'amber' }
  if ((rep.sybilOrSlashed ?? []).includes(p)) return { label: 'Flagged', tone: 'bad' }
  if ((rep.trustedSellers ?? []).includes(p)) return { label: 'Trusted peer', tone: 'ok' }
  const v = (rep.vectors ?? []).find((x) => x.subjectPub?.toLowerCase() === p)
  if (v && (v.settledVolumeSats ?? 0) > 0) return { label: 'Active peer', tone: 'amber' }
  return { label: 'New peer', tone: 'amber' }
}

export function peerDisplayName(p: PeerInfo): string {
  return p.handle || `Peer ${p.pub.slice(0, 6)}`
}

export function humanUsageRights(raw?: string): string {
  const r = (raw || '').toLowerCase()
  if (!r || r === 'internal_only' || r === 'private_use') return 'Private use'
  if (r === 'commercial') return 'Commercial use'
  if (r === 'resale') return 'Resale allowed'
  return r.replace(/_/g, ' ')
}

export function humanFreshness(raw?: string): string {
  const r = (raw || '').toLowerCase()
  if (!r) return 'Verified snapshot'
  if (r === 'live' || r === 'realtime') return 'Live feed'
  if (r === 'daily') return 'Updated daily'
  if (r === 'static') return 'Snapshot'
  return r.replace(/_/g, ' ')
}

export interface GroupedReceipt {
  receipt: Receipt
  count: number
}

/**
 * Collapses repeated receipts that have the exact same answer text into a single entry
 * so each unique verified statement appears once in the list (with a quiet ×N count).
 */
export function deduplicateReceipts(list: Receipt[]): GroupedReceipt[] {
  const out: GroupedReceipt[] = []
  const byText = new Map<string, GroupedReceipt>()
  for (const r of list) {
    const norm = (r.answer || '').trim().toLowerCase().replace(/\s+/g, ' ')
    const key = norm || receiptKey(r)
    const existing = byText.get(key)
    if (existing) {
      existing.count += 1
    } else {
      const grp: GroupedReceipt = { receipt: r, count: 1 }
      byText.set(key, grp)
      out.push(grp)
    }
  }
  return out
}

export interface GroupedFact {
  fact: FeedFragment
  count: number
}

/**
 * Collapses duplicate entries with identical visible text within the same notebook.
 */
export function deduplicateFacts(list: FeedFragment[]): GroupedFact[] {
  const out: GroupedFact[] = []
  const byKey = new Map<string, GroupedFact>()
  for (const f of list) {
    const info = describeFact(f)
    const key = `${f.shard}|${info.title.toLowerCase().replace(/\s+/g, ' ')}`
    const existing = byKey.get(key)
    if (existing) {
      existing.count += 1
    } else {
      const grp: GroupedFact = { fact: f, count: 1 }
      byKey.set(key, grp)
      out.push(grp)
    }
  }
  return out
}

export interface GroupedWant {
  want: NonNullable<State['net']['unmatchedWants']>[number]
  count: number
}

/**
 * Collapses duplicate buyer requests with the same normalized query stem.
 */
export function deduplicateWants(list: NonNullable<State['net']['unmatchedWants']>): GroupedWant[] {
  const out: GroupedWant[] = []
  const byKey = new Map<string, GroupedWant>()
  for (const w of list) {
    const stem = (w.query || '')
      .toLowerCase()
      .replace(/#\d+\b/g, '')
      .replace(/\b[0-9a-f]{6,}\b/g, '')
      .replace(/\s+/g, ' ')
      .trim()
    const key = `${w.domain}|${stem || w.wantId}`
    const existing = byKey.get(key)
    if (existing) {
      existing.count += 1
    } else {
      const grp: GroupedWant = { want: w, count: 1 }
      byKey.set(key, grp)
      out.push(grp)
    }
  }
  return out
}
