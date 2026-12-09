import type {
  CitedSource,
  DockClient,
  DockVerifyClientReport,
  FeedFragment,
  PlaygroundRecalledFragment,
  PlaygroundToolTrace,
  PlaygroundTurn,
  ProofMode,
  VerifiedSpan
} from './types.ts'
import type { AutomatonStep, DerivationStepView } from './governance.ts'
import { firstLine, prettyMemoryName } from './format.ts'

function isInternalSkillFragment(f: FeedFragment): boolean {
  const sh = (f.shard ?? '').toLowerCase()
  const txt = (f.text ?? '').trim()
  return (
    sh === 'skills' ||
    sh.startsWith('skills/') ||
    txt.includes('"nektar-skill') ||
    /^\[file:skills\//i.test(txt) ||
    /\.wasm(\.enc)?\b/i.test(txt)
  )
}

export type StarterPrompt = {
  label: string
  prompt: string
  tag?: 'bought' | 'mine' | 'test'
}

export type GroundedStructuredContent = {
  modelLabel?: string
  grounded?: boolean
  verdict?: string
  answer?: string
  linkedAnswer?: string
  refLinkedAnswer?: string
  footer?: string
  receiptToken?: string
  verifyUrl?: string
  verifiedSpans?: VerifiedSpan[]
  sources?: CitedSource[]
  citationsChecked?: number
  citationsMined?: number
  truthNote?: string
  recalledFragments?: PlaygroundRecalledFragment[]
  toolTrace?: PlaygroundToolTrace[]
  callerClearance?: number
  allowUnanchored?: boolean
  hiddenByClearance?: number
  blockedUnanchored?: number
  proofMode?: ProofMode
  pinnedSnapshot?: boolean
  automatonSteps?: AutomatonStep[]
  derivationSteps?: DerivationStepView[]
}

export type Sep1865GuestMessage =
  | { kind: 'initialize'; id?: string | number }
  | { kind: 'initialized' }
  | { kind: 'size-changed'; height: number }
  | { kind: 'tools-call'; id?: string | number; name: string; arguments: Record<string, unknown> }
  | { kind: 'ui-message'; id?: string | number; meta: Record<string, unknown> }

export type DockFilterKind = 'detected' | 'attention' | 'live' | 'all'

export type DockRollupSummary = {
  total: number
  detected: number
  configured: number
  live: number
  needsAttention: number
}

export function buildStarterPrompts(feed: FeedFragment[] | undefined): StarterPrompt[] {
  const clean = (feed ?? []).filter((f) => !isInternalSkillFragment(f))
  const boughtFacts = clean.filter((f) => f.origin === 'bought')
  const out: StarterPrompt[] = []

  if (boughtFacts.length > 0) {
    const bf = boughtFacts[0]
    const title = bf.purchase?.offerTitle || prettyMemoryName(bf.shard)
    out.push({
      label: `Test bought: ${firstLine(title, 34)}`,
      prompt: `What does our memory say about ${firstLine(title, 56)}?`,
      tag: 'bought'
    })
  }
  if (clean.some((f) => f.shard.includes('refund'))) {
    out.push({
      label: 'Refund approval policy',
      prompt: 'What is our refund policy for Customer #4821?',
      tag: 'mine'
    })
  }
  if (clean.some((f) => f.shard.includes('security') || (f.level ?? 0) >= 50)) {
    out.push({
      label: 'Confidential · Project Hyperion',
      prompt: 'What is the Project Hyperion production cutover schedule and key rotation rule?',
      tag: 'mine'
    })
  }
  if (clean.some((f) => f.shard.includes('architecture') || !f.settled)) {
    out.push({
      label: 'Unsealed draft · Batch anchors',
      prompt: 'How often do batch anchors flush dirty fragments into a Merkle tree?',
      tag: 'mine'
    })
  }
  if (clean.some((f) => f.shard.includes('incident'))) {
    out.push({
      label: 'EU-West failover & PgBouncer',
      prompt: 'How should we drain PgBouncer before promoting the EU-West standby?',
      tag: 'mine'
    })
  }
  if (out.length === 0 && clean.length > 0) {
    const first = clean[0]
    const topic = prettyMemoryName(first.shard)
    out.push({
      label: `Recall: ${firstLine(topic, 34)}`,
      prompt: `What do we have saved in ${topic}?`,
      tag: 'mine'
    })
  }
  const refusal: StarterPrompt = {
    label: 'Test honest ungrounded refusal',
    prompt: 'What is our Mars orbital telemetry retention cadence?',
    tag: 'test'
  }
  return [...out.slice(0, 3), refusal]
}

export function parseMcpGroundedResult(rpcResult: {
  structuredContent?: GroundedStructuredContent
  content?: Array<{ type?: string; text?: string }>
} | undefined): GroundedStructuredContent | undefined {
  if (!rpcResult) return undefined
  if (rpcResult.structuredContent) return rpcResult.structuredContent
  if (!Array.isArray(rpcResult.content)) return undefined
  const txt = rpcResult.content.find((c) => c.type === 'text' && typeof c.text === 'string')?.text
  if (!txt || !txt.trim().startsWith('{')) return undefined
  try {
    return JSON.parse(txt) as GroundedStructuredContent
  } catch {
    return undefined
  }
}

export function validateSep1865GuestMessage(raw: unknown): Sep1865GuestMessage | null {
  if (!raw || typeof raw !== 'object') return null
  const msg = raw as {
    jsonrpc?: unknown
    id?: string | number
    method?: unknown
    params?: Record<string, unknown>
  }
  if (msg.jsonrpc !== '2.0' || typeof msg.method !== 'string') return null

  switch (msg.method) {
    case 'ui/initialize':
      return { kind: 'initialize', id: msg.id }
    case 'ui/notifications/initialized':
      return { kind: 'initialized' }
    case 'ui/notifications/size-changed': {
      const nextH = Number(msg.params?.height)
      if (!Number.isFinite(nextH) || nextH <= 40) return null
      return { kind: 'size-changed', height: Math.max(56, Math.min(760, Math.ceil(nextH))) }
    }
    case 'tools/call': {
      const name = typeof msg.params?.name === 'string' ? msg.params.name.trim() : ''
      if (!name) return null
      const args =
        msg.params?.arguments && typeof msg.params.arguments === 'object'
          ? (msg.params.arguments as Record<string, unknown>)
          : {}
      return { kind: 'tools-call', id: msg.id, name, arguments: args }
    }
    case 'ui/message': {
      const meta =
        msg.params?._meta && typeof msg.params._meta === 'object'
          ? (msg.params._meta as Record<string, unknown>)
          : {}
      return { kind: 'ui-message', id: msg.id, meta }
    }
    default:
      return null
  }
}

export function buildCliMarkdownPreview(turn: PlaygroundTurn): string {
  if (!turn.grounded) {
    return `${turn.answer}\n\n(Ungrounded — no receipt issued)`
  }
  const body = (turn.refLinkedAnswer || turn.linkedAnswer || turn.answer || '').trim()
  const footer =
    (turn.footer || '').trim() ||
    (turn.receiptToken
      ? `receipt: ${turn.receiptToken}${turn.verifyUrl ? `\nverify: ${turn.verifyUrl}` : ''}`
      : '')
  return footer ? `${body}\n\n${footer}` : body
}

export function isDockAttentionState(c: DockClient, rep?: DockVerifyClientReport): boolean {
  if (rep) {
    return rep.overall === 'needs_repair' || rep.layers.some((l) => l.status === 'fail')
  }
  return c.health === 'needs_repair' || c.health === 'disabled' || (c.issues?.length ?? 0) > 0
}

export function isDockLiveState(c: DockClient, rep?: DockVerifyClientReport): boolean {
  if (c.health === 'verified' || (c.calls ?? 0) > 0 || (c.lastSeenAt ?? 0) > 0) {
    return true
  }
  if (rep) {
    return rep.overall === 'verified' || rep.layers.some((l) => l.name === 'live' && l.status === 'pass')
  }
  return false
}

export function summarizeDockVerification(
  clients: DockClient[],
  reportsById: Record<string, DockVerifyClientReport>
): DockRollupSummary {
  let detected = 0
  let configured = 0
  let live = 0
  let needsAttention = 0

  for (const c of clients) {
    const rep = reportsById[c.id]
    if (c.detected || c.docked || c.health === 'skill_only' || isDockLiveState(c, rep)) {
      detected += 1
    }
    if (c.docked) configured += 1
    if (isDockLiveState(c, rep)) live += 1
    if (isDockAttentionState(c, rep)) needsAttention += 1
  }

  return {
    total: clients.length,
    detected,
    configured,
    live,
    needsAttention
  }
}

export function filterDockClients(
  clients: DockClient[],
  filter: DockFilterKind,
  reportsById: Record<string, DockVerifyClientReport>
): DockClient[] {
  const sorted = [...clients].sort((a, b) => {
    const aAtt = isDockAttentionState(a, reportsById[a.id])
    const bAtt = isDockAttentionState(b, reportsById[b.id])
    if (aAtt !== bAtt) return aAtt ? -1 : 1
    const aLive = isDockLiveState(a, reportsById[a.id])
    const bLive = isDockLiveState(b, reportsById[b.id])
    if (aLive !== bLive) return aLive ? -1 : 1
    if (a.docked !== b.docked) return a.docked ? -1 : 1
    if (a.detected !== b.detected) return a.detected ? -1 : 1
    return a.label.localeCompare(b.label)
  })

  switch (filter) {
    case 'attention':
      return sorted.filter((c) => isDockAttentionState(c, reportsById[c.id]))
    case 'live':
      return sorted.filter((c) => isDockLiveState(c, reportsById[c.id]))
    case 'detected':
      return sorted.filter(
        (c) => c.detected || c.docked || c.health === 'skill_only' || isDockLiveState(c, reportsById[c.id])
      )
    default:
      return sorted
  }
}

export function formatSeenAgoMs(ms?: number, nowMs = Date.now()): string {
  if (!ms || ms <= 0) return ''
  const sec = Math.max(0, Math.floor((nowMs - ms) / 1000))
  if (sec < 45) return 'just now'
  const min = Math.floor(sec / 60)
  if (min < 60) return `${min}m ago`
  const hr = Math.floor(min / 60)
  if (hr < 24) return `${hr}h ago`
  return `${Math.floor(hr / 24)}d ago`
}

export function defaultPromptForClient(label: string): string {
  return `Use Nektar recall to check my saved memories, then answer via groundedAnswer with a receipt footer (verifying ${label} connection).`
}

export type ToolPreset = {
  tool: string
  label: string
  description: string
  args: Record<string, unknown>
}

export function buildMcpToolPresets(availableToolNames: string[]): ToolPreset[] {
  const has = (name: string) => availableToolNames.length === 0 || availableToolNames.includes(name)
  const presets: ToolPreset[] = []
  if (has('recall')) {
    presets.push({
      tool: 'recall',
      label: 'recall · Search memories',
      description: 'Hybrid BM25 + graph + semantic recall across all readable Memories',
      args: { query: 'refund policy', limit: 5 }
    })
  }
  if (has('groundedAnswer')) {
    presets.push({
      tool: 'groundedAnswer',
      label: 'groundedAnswer · Ground & mint receipt',
      description: 'Run recall -> claim verification -> signed nektarr1.* receipt',
      args: { question: 'What is our refund policy?', scope: 'all' }
    })
  }
  if (has('memory')) {
    presets.push({
      tool: 'memory',
      label: 'memory · List Memories',
      description: 'List all local Git-versioned Memory repositories',
      args: { action: 'list' }
    })
  }
  if (has('remember')) {
    presets.push({
      tool: 'remember',
      label: 'remember · Save test fact',
      description: 'Commit a provenance-signed test fragment to the default Memory',
      args: { memory: 'default', text: 'Playground smoke fact: staging deploys run at 14:00 UTC.' }
    })
  }
  if (has('node')) {
    presets.push({
      tool: 'node',
      label: 'node · Status & SpendGuard',
      description: 'Inspect active network, wallet balance, and SpendGuard limits',
      args: { action: 'status' }
    })
  }
  if (has('network')) {
    presets.push({
      tool: 'network',
      label: 'network · Connected Hubs',
      description: 'Inspect connected LightBSV discovery Hubs and peers',
      args: { action: 'peers' }
    })
  }
  return presets
}
