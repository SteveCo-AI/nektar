export type DiffLine = {
  op: ' ' | '+' | '-'
  text: string
}

export type FragmentRevision = {
  rev: number
  branch?: string
  commitHash: string
  parentHash?: string
  text: string
  message: string
  author: string
  timestamp: number
  anchorTxid?: string
  blockHeight?: number
  settled: boolean
  diff: DiffLine[]
}

type PurchaseProvenance = {
  sellerHandle: string
  sellerPub: string
  hubName: string
  hubUrl: string
  priceSats: number
  dealTxid: string
  purchasedAt: number
  offerTitle: string
}

type HubDepthEntry = {
  url: string
  name: string
  connected: boolean
  latencyMs: number
  offersCount: number
  requestsCount: number
  toolsCount: number
  avgPriceSats: number
  minPriceSats: number
  maxPriceSats: number
}

export type PolicySortPreference = 'policy_fit' | 'best_price' | 'domain_first'

export type PiiScrubMode = 'redact' | 'block'

type CedarDecision = {
  decision: 'ALLOW' | 'DENY'
  reasons: string[]
  violatedRules: string[]
  policyHash: string
}

type ActivePolicySummary = {
  policyId: string
  policyHash: string
  roles: string[]
  domains: string[]
  maxPerDeal: number
  maxPerDay: number
  zeroConfMax: number
  sortPreference: PolicySortPreference
  piiScrubMode: PiiScrubMode
  requireAnchored: boolean
  killSwitch: boolean
  cedarDsl: string
}

type OfferReputationSummary = {
  compositeBp: number
  accBp: number
  dispBp: number
  predBp: number
  directDeals: number
  uniqueCounterparties: number
  settledVolumeSats: number
  faultCount: number
  trustTier: 'trusted' | 'sandbox' | 'blocked' | string
  newcomerSandbox: boolean
}

export type MarketQuoteEntry = {
  id: string
  side: 'ask' | 'bid' | 'my_ask'
  priceSats: number
  domain: string
  title: string
  hubName: string
  hubUrl: string
  counterparty: string
  sellerPub?: string
  relevantToShelf: boolean
  shard?: string
  records?: number
  sealed?: boolean
  fillableNow?: boolean
  grade?: string
  unitCount?: number
  queryPriceSats?: number
  hasQueryProbe?: boolean
  hasBond?: boolean
  bondSats?: number
  reputation?: OfferReputationSummary
  policyScore: number
  policyMatch: boolean
  withinPolicyCap: boolean
  matchesPolicyDomain: boolean
  policyReasons: string[]
  violatedRules: string[]
}

type RealDealPoint = {
  id: string
  at: number
  role: 'seller' | 'buyer'
  deltaSats: number
  priceSats: number
  shard: string
  cause: string
  txid?: string
  counterpartyPub?: string
  deliveredPreview?: string
  canRate?: boolean
}

type MarketBook = {
  shelfDomains: string[]
  activePolicy: ActivePolicySummary
  bids: MarketQuoteEntry[]
  offers: MarketQuoteEntry[]
  quotes: MarketQuoteEntry[]
  myDeals: RealDealPoint[]
  hubDepth: HubDepthEntry[]
  mutedSellers?: string[]
  summary: {
    listedCount: number
    totalNotebooks: number
    shelfMinAsk: number
    shelfMaxAsk: number
    shelfMedianAsk: number
    allMinAsk: number
    allMaxAsk: number
    matchingBidsCount: number
    compliantOffersCount: number
    totalEarnedSats: number
    totalSpentSats: number
    netSats: number
    activeOffers: number
    openRequests: number
    onlineHubs: number
  }
}

export type OfferProbeResult = {
  paidSats: number
  paymentTxid?: string
  spvVerifiedCount: number
  truthNote?: string
  item?: {
    shard: string
    seq: number
    text: string
    anchorTxid?: string
    grade?: string
  }
}

export type RecentBuyAudit = {
  offerId?: string
  title: string
  shard: string
  seq?: number
  dealId?: string
  paymentTxid?: string
  priceSats: number
  sellerHandle: string
  sellerPub?: string
  spvVerified?: boolean
  nmuGrade?: string
  previewText?: string
  truthNote?: string
  ratedOutcome?: 'useful' | 'misleading'
}

export type NetworkOffer = {
  id: string
  shard?: string
  title: string
  summary: string
  previewSample?: string
  domain: string
  domains?: string[]
  sellerHandle: string
  sellerPub: string
  hubUrl: string
  hubName: string
  priceSats: number
  satsPer1kUnits?: number
  grade?: string
  unitCount?: number
  freshnessClass?: string
  subjectVersion?: string
  usageRights?: string
  ontologyId?: string
  enabledModes?: string[]
  queryPriceSats?: number
  queryEndpoint?: string
  hasBond?: boolean
  bondSats?: number
  declaredBondSats?: number
  settlementMode?: 'escrow' | 'brc29' | string
  reputation?: OfferReputationSummary
  records: number
  sealed: boolean
  updatedAt: number
  deliveredText: string
  jurisdiction?: 'global' | 'eu_gdpr' | 'ch_finma' | 'us_soc2'
  clearanceLevel?: number
  keyEpoch?: number
  quorumSigned?: boolean
  quorumLabel?: string
  instanceDagSigned?: boolean
  consensusBlockHeight?: number
  consensusTimeUnix?: number
  zkPrivateBuySupported?: boolean
}

type AnchorPolicy = {
  mode: 'auto' | 'manual'
  cadenceSec: number
}

type AORGKind = 'episode' | 'derived' | 'refinement'

export type FragmentClaim = {
  index: number
  text: string
  literal?: string
  claimHash?: string
  startOffset?: number
  endOffset?: number
  active: boolean
  status?: 'active' | 'superseded' | 'contradicted'
  supersededBy?: string
  supersededByText?: string
  contradicted?: string
  reason?: string
  updatedAt?: number
}

type RefinementEdgeView = {
  targetShard: string
  targetSeq?: number
  targetHdp?: string
  targetLeaf?: string
  targetClaim?: number
  claimIndex?: number
  targetClaimHash?: string
  sourceClaim?: number
  kind: 'derived_from' | 'refines' | 'supersedes' | 'qualifies' | 'contradicts' | 'corroborates' | 'supports' | string
  reason?: string
  note?: string
}

type AccessAuditEntry = {
  id: string
  at: number
  actor: string
  action: 'recall' | 'groundedAnswer' | 'verify' | 'decrypt' | string
  shard: string
  seq?: number
  callerClearance: number
  requiredClearance: number
  outcome: 'allowed' | 'blocked_clearance' | 'blocked_spv' | string
  spvVerified: boolean
  detail?: string
}

type KeyLifecycleEvent = {
  id: string
  epoch: number
  action: 'created' | 'rotated' | 'revoked' | string
  at: number
  pubKeyPrefix: string
  reason: string
  validBeforeEpoch?: number
}

type KeyLifecycleState = {
  activeEpoch: number
  status: 'active' | 'revoked' | string
  scheme: string
  activePubPrefix: string
  rotatedCount: number
  revokedEpochs: number[]
  lastRotatedAt?: number
  events: KeyLifecycleEvent[]
}

export type MemoryModality = 'fact' | 'hypothesis' | 'obligation'
export type ProofMode = 'exact' | 'derivation' | 'formal_derivation' | 'zk_private'

type DecisionChainEntry = {
  id: string
  at: number
  kind: 'ground' | 'market_buy' | 'box_call' | 'policy' | 'retract' | 'key_event'
  automatonState: 'q_accept' | 'q_reject'
  actor: string
  summary: string
  blockHeight: number
  consensusTimeUnix: number
  policyHash: string
  receiptToken?: string
  shard?: string
  sats?: number
}

type TrustReportSummary = {
  rfc9162LogSize: number
  rfc9162Verified: boolean
  keyEpoch: number
  keyStatus: 'valid' | 'rotated_valid' | 'revoked' | 'invalid'
  activeClaimsCount: number
  supersededClaimsCount: number
  contradictedClaimsCount: number
  clearanceRequired: number
  clearanceSatisfied: boolean
  envelopeScheme: string
  premiseAncestorsVerified: number
  proofMode?: ProofMode
  quorumLabel?: string
  automatonVerified?: boolean
  automatonState?: 'q_accept' | 'q_reject' | string
  consensusBlockHeight?: number
  consensusTimeUnix?: number
  verifiedAsOfBlock?: number
  zkClearanceHidden?: boolean
  combinedPolicyHash?: string
}

export type FeedFragment = {
  shard: string
  seq: number
  hdp: string
  text: string
  aorgKind?: AORGKind
  claims?: FragmentClaim[]
  refines?: RefinementEdgeView[]
  keyEpoch?: number
  envelopeScheme?: string
  modality?: MemoryModality
  slaDeadline?: string
  retracted?: boolean
  retractedAtBlock?: number
  retractionReason?: string
  shredded?: boolean
  quorumRequired?: number
  quorumTotal?: number
  quorumSigners?: string[]
  encrypted?: boolean
  borgGroup?: string
  level: number
  class?: string
  batchN: number
  anchorTxid?: string
  blockHeight?: number
  consensusTimeUnix?: number
  settled?: boolean
  tainted?: boolean
  createdAt: number
  path?: string
  mediaType?: string
  chirpUrl?: string
  mpeRoot?: string
  commitHash?: string
  activeBranch?: string
  branches?: string[]
  origin?: 'authored' | 'bought'
  purchase?: PurchaseProvenance
  revisions?: FragmentRevision[]
}

export type RepoAnchorSummary = {
  n: number
  size: number
  txid: string
  R: string
  Rp: string
  settled: boolean
  blockHeight: number
  createdAt: number
}

type RepoTag = {
  repo: string
  tag: string
  commitHash: string
  anchorTxid?: string
  anchorN: number
  message?: string
  authorPub?: string
  signature?: string
  createdAt: number
}

type UnifiedDiffLine = {
  op: ' ' | '+' | '-' | string
  text: string
}

type UnifiedFileDiff = {
  status: 'added' | 'modified' | 'deleted' | string
  path: string
  binary?: boolean
  additions: number
  deletions: number
  lines?: UnifiedDiffLine[]
}

type BlameLine = {
  lineNo: number
  text: string
  commitHash: string
  authorPub?: string
  modelId?: string
  timestamp: number
  anchorTxid?: string
  anchorN: number
}

type MergeConflict = {
  path: string
  baseText?: string
  oursText?: string
  theirsText?: string
  binary?: boolean
}

type CapsuleVerifyReport = {
  ok: boolean
  repo: string
  branch: string
  headCommit: string
  commitsVerified: number
  treesVerified: number
  blobsVerified: number
  anchorsVerified: number
  settledAnchors: number
  genesisShardId?: string
  reason?: string
}

type TreeDiffEntry = {
  kind: 'added' | 'modified' | 'deleted' | string
  path: string
  oldBlobHash?: string
  newBlobHash?: string
}

type CapsuleInspectResult = {
  repo: string
  branch: string
  genesisPub?: string
  genesisShardId?: string
  ownerPub?: string
  headCommit?: string
  exportedAt: number
  verification: CapsuleVerifyReport
  commits: RepoCommit[]
  tree?: { treeHash?: string; entries?: RepoTreeEntry[] }
  blobs?: Record<string, RepoBlob>
  anchors?: RepoAnchorSummary[]
  localExists: boolean
  diffVsLocal?: TreeDiffEntry[]
}

type RepoSummary = {
  repo: string
  branch: string
  branches: string[]
  tags?: RepoTag[]
  genesisPub?: string
  genesisShardId?: string
  headCommit?: string
  commitCount: number
  fileCount: number
  fragmentCount: number
  receiptCount?: number
  anchorCount: number
  settledAnchors: number
  headAnchorTxid?: string
  headAnchorN: number
  updatedAt: number
  latestMessage?: string
  anchors?: RepoAnchorSummary[]
}

type RepoParentRef = {
  commitHash: string
  anchorTxid?: string
  anchorVout?: number
  repoGenesis?: string
}

export type RepoCommit = {
  v: number
  commitHash: string
  repo: string
  branch: string
  seq?: number
  parents?: RepoParentRef[]
  treeHash: string
  mpeRoot: string
  authorPub: string
  modelId: string
  policyCommit?: string
  message: string
  timestamp: number
  signature: string
  anchorTxid?: string
  anchorN: number
  fragmentLeaf?: string
}

export type RepoTreeEntry = {
  mode: string
  path: string
  blobHash: string
  mediaType: string
  size: number
  contentSha256: string
  chirpUrl?: string
  encrypted?: boolean
}

export type RepoBlob = {
  blobHash: string
  path: string
  mediaType: string
  size: number
  contentSha256: string
  inline?: string
  chirpUrl?: string
  encrypted?: boolean
  borgGroup?: string
  borgEpoch?: number
}

export type Receipt = {
  seq: number
  tool: string
  sats: number | null
  shards: string[]
  at: number | null
  url: string
  token?: string
  answer?: string
  anchored?: boolean
  verdict?: 'green' | 'amber' | 'red'
  zkAttested?: boolean
  zkCircuitId?: string
  zkTier?: string
  zkProofCommit?: string
}

type Host = {
  url: string
  state: string
  saved?: boolean
}

type PendingApproval = {
  id: string
  reason: string
  maxExtraSats: number
  operationId: string
  awakeableId?: string
  expiresAt: string
}

type AutomationOp = {
  role: string
  kind: string
  state: string
  lastError?: string
}

export type DealFeedEntry = {
  op: string
  at: number
  to: string
  cause: string
  role?: 'buyer' | 'seller' | string
  priceSats?: number
  shard?: string
  paymentTxid?: string
  deliveredText?: string
  zkScheme?: string
  zkTier?: 'gear1_plonk' | 'gear2_groth16' | string
  verdictOutpoint?: string
  ciphertextMode?: string
  matchAudit?: {
    mode?: string
    action?: string
    score?: number
    confidence?: number
    reason?: string
    fallback?: boolean
  }
}

export type MarketTapeEvent = {
  id: string
  kind: 'want' | 'offer' | 'deal' | string
  side: 'buy' | 'sell' | 'clear' | string
  domains?: string[]
  summary?: string
  sats: number
  pub?: string
  shard?: string
  status?: string
  isSelf?: boolean
  at: number
}

export type PulseSignal = {
  seq: number
  event: string
  ts: number
  tape?: MarketTapeEvent
}

type WaitRow = {
  actionId?: string
  operationId: string
  kind: string
  status: string
  deferClass?: string | null
  lastError?: string | null
  attempts: number
  nextAt: number
}

type WorkflowRuntime = {
  executor: string
  adminUrl: string | null
  pending: WaitRow[]
  nextAt: number | null
  journal: Array<{ op: string; at: number; to: string; cause: string }>
}

type StandingOrderSummary = {
  orderId: string
  invocationId?: string
  status: string
  domains: string[]
  query?: string
  ontologyId?: string
  maxSats: number
  minGrade?: string
  pricingMode?: string
  targetShard?: string
  agentId?: string
}

type ListedShard = {
  shard: string
  domains: string[]
  records: number
  works: number
  earned: number
  offers: string
  active?: boolean
  grade?: 'S' | 'A' | 'B' | 'C' | string
  unitCount?: number
  modes?: string[]
  priceSats?: number
  pricePerUnit?: boolean
  queryPriceSats?: number
  subscriptionPriceSats?: number
  freshnessClass?: string
  usageRights?: string
  description?: string
  previewSample?: string
  jurisdiction?: 'global' | 'eu_gdpr' | 'ch_finma' | 'us_soc2'
  clearanceLevel?: number
}

type CommodityTickerRow = {
  ontologyId: string
  grade: 'S' | 'A' | 'B' | 'C' | string
  pricingMode: 'spot' | 'per_query' | 'subscription' | string
  minSatsPer1kUnits: number
  medianSatsPer1kUnits: number
  minSatsPerTriple: string
  medianSatsPerTriple: string
  minAskSats: number
  activeOffers: number
  bondedSellers: number
  liveFeeds: number
  totalUnitsAvailable: number
  domains?: string[]
  sampleShards?: string[]
}

type CommodityTickerResponse = {
  rows: CommodityTickerRow[]
  updatedAt: number
  advisoryNote: string
}

type PeerInfo = {
  pub: string
  handle?: string
  publicUrl?: string
  bboxOffice?: string
  sellDomains?: string[]
  bountyDomains?: string[]
  isHub?: boolean
}

type BountyInfo = {
  id: string
  domain: string
  question: string
  rewardSats: number
  filled: number
  maxFills: number
}

type UnmatchedWant = {
  wantId: string
  domain: string
  query: string
  maxSats: number
  seenAt: number
  hubUrl?: string
}

type PolicyRow = {
  policyHash: string
  policyId: string
  approvedAt: number
  approvedBy: string
  revokedAt?: number
  active: boolean
  policy: {
    roles: string[]
    domains?: string[]
    sortPreference?: PolicySortPreference
    limits: Record<string, number>
    seller?: Record<string, unknown>
    aiMatching?: Record<string, unknown>
  } | null
}

type AIStatus = {
  enabled: boolean
  mode: string
  requests?: number
  rejections?: number
  escalations?: number
  fallbacks?: number
  errors?: number
  avgLatencyMs?: number
  endpoint?: string
  model?: string
  circuitOpen?: boolean
}

type AssetBasketItem = {
  outpoint: string
  txid: string
  vout: number
  satoshis: number
  spendable: boolean
  tags?: string[]
  customInstructions?: string
  meta?: Record<string, unknown>
}

type AssetBasketSummary = {
  basket: string
  title: string
  description: string
  count: number
  totalSats: number
  items: AssetBasketItem[]
  error?: string
}

type EconomicsSummary = {
  tokensIn: number
  tokensOut: number
  tokensSaved: number
  earnedSats: number
  spentSats: number
  netSats: number
  factsBought: number
  factsSold: number
  workBounties: number
  estSavedUsdCents: number
}

type EconomicsState = {
  today: EconomicsSummary
  allTime: EconomicsSummary
}

type ReputationVector6D = {
  net?: string
  subjectPub: string
  ontologyId: string
  subjectRole?: 'seller' | 'buyer' | string
  accBp: number
  consBp: number
  dispBp: number
  predBp: number
  collabBp: number
  provBp: number
  eigenTrustBp: number
  compositeBp: number
  directDeals: number
  attestCount: number
  uniqueCounterparties?: number
  settledVolumeSats?: number
  updatedAt: number
}

type ReputationAttestation = {
  attestHash: string
  role: 'buyer_rates_seller' | 'seller_rates_buyer' | string
  issuerPub: string
  subjectPub: string
  ontologyId: string
  dealId: string
  dealReceiptHash: string
  token: string
  evidenceHash?: string
  accBp: number
  consBp: number
  dispBp: number
  predBp: number
  collabBp: number
  provBp: number
  compositeBp: number
  createdAt: number
}

type DealOutcome = {
  dealId: string
  subjectPub: string
  ontologyId: string
  exitCode: number
  note?: string
  recordedAt: number
}

type ReputationState = {
  ontologyId: string
  ontologies: string[]
  vectors: ReputationVector6D[]
  attestations: ReputationAttestation[]
  outcomes: DealOutcome[]
  trustedSellers?: string[] | null
  sandboxSellers?: string[] | null
  priorityBuyers?: string[] | null
  sybilOrSlashed?: string[] | null
  sybilOrUntrusted?: string[] | null
  advisoryNote: string
}

type DistillQuarantine = {
  id: string
  shard: string
  seq: number
  ruleId: string
  contentHash: string
  createdAt: number
}

type SleepCycleState = {
  status?: string
  lastRunAt?: number
  totalRuns?: number
  totalDistilled?: number
  totalQuarantined?: number
  totalDropped?: number
  totalSuperseded?: number
  priceDecayed?: number
  lastError?: string
}

type DistillState = {
  distilledCount: number
  quarantinedCount: number
  quarantined: DistillQuarantine[]
  marketShards: string[]
  idleSeconds: number
  lastCycle?: SleepCycleState
}

type MicroEarnerState = {
  enabled: boolean
  status: 'funded_idle' | 'earning' | 'disabled' | 'error' | string
  targetFloatSats: number
  balanceSats: number
  earnedSatsTotal: number
  tasksCompleted: number
  bountiesSubmitted: number
  lastRunAt: number
  lastError?: string
}

type WatchdogStatus = {
  ok: boolean
  spendPaused: boolean
  pausedReason?: string
  clockStatus: string
  clockOffsetMs: number
  clockCheckedAt?: number
  clockServer?: string
  clockError?: string
  spendBreakerState: string
  slashEventsWindow: number
  consecutiveSpendErrors: number
  isolatedPeers?: string[]
  lastTrippedAt?: number
  lastTripReason?: string
}

type BackupStatus = {
  configured: boolean
  target?: string
  intervalSec?: number
  keep?: number
  lastBackupAt?: number
  lastArchive?: string
  lastLocation?: string
  lastSizeBytes?: number
  lastSha256?: string
  lastError?: string
  totalBackups: number
  walletMode?: string
  identityBackupHint?: string
}

type EmbeddedHubState = {
  ready?: boolean
  overlayOrigin?: string
  topics?: string[]
  lookups?: string[]
  defaultBboxOffice?: string
  defaultBstoreBucket?: string
}

type WithholdingWarning = {
  host: string
  missingPub: string
}

export type XRayEvent = {
  id: string
  at: number
  agent: string
  action: 'recall' | 'remember' | 'ground' | 'proxy' | 'ingest' | 'watch' | string
  shard: string
  count: number
  tokensSaved: number
  latencyMs: number
  summary?: string
}

type ShardHandoff = {
  shard: string
  writtenBy?: string
  recalledBy?: string[]
  recallCount: number
  tokensSaved: number
}

export type ClaimableMatch = {
  id: string
  kind: 'bounty' | 'want' | string
  bountyId?: string
  domain: string
  question: string
  rewardSats: number
  matchShard: string
  matchSeq: number
  rawPreview: string
  scrubbedPreview: string
  redactions: number
  verdict: 'clean' | 'redacted' | string
}

type WatchedRepoInfo = {
  repoId: string
  rootPath: string
  shard: string
  headCommit: string
  lastIndexedAt: number
  autoWatch: boolean
}

export type State = {
  network: string
  marketEnabled?: boolean
  model: string
  pub: string
  uptimeSec: number
  hub?: EmbeddedHubState | null
  loop: { steps: { name: string; done: boolean }[]; done: number; frontier: string; next: string }
  treasury: {
    address?: string | null
    identityPub?: string | null
    sats: number
    confirmedSats?: number
    unprovenSats?: number
    reservedSats?: number
    spent?: number
    spent24h?: number
    dailySpent?: number
    dailyCapSats?: number
    perDealCapSats?: number
    spendGuard?: {
      spentToday: number
      maxPerDay: number
      maxFee: number
      txCount: number
    } | null
    vault?: {
      txid: string
      sats: number
      maxPerSpendSats: number
      paused: boolean
    } | null
    utxos: number
    fuelUtxos?: number
    reserveUtxos?: number
    defaultUtxos?: number
    walletMode?: string
    custody?: 'brc100-readonly' | 'bsv-desktop' | 'embedded' | string
    brc100?: import('./custodyZk').Brc100WalletState
    baskets?: AssetBasketSummary[]
    basketItems?: number
    basketLockedSats?: number
    feeRateSatPerKB?: number
    funded: boolean
    payments: string
  }
  receipts: { count: number; earned: number; earned24h: number; amounts: number[]; list: Receipt[] }
  memory: { shards: number; repos?: number; records: number; anchored: number; unproven: number; coverage: number; prover: string }
  zk?: import('./custodyZk').ZkReadinessState & {
    srsProvenance?: string
    srsSynthetic?: boolean
    groth16Production?: boolean
    compiledCircuits?: string[]
    cacheDir?: string
  }
  repos?: RepoSummary[]
  watchedRepos?: WatchedRepoInfo[]
  xray?: XRayEvent[]
  handoffs?: Record<string, ShardHandoff>
  claimable?: ClaimableMatch[]
  feed?: FeedFragment[]
  ai?: AIStatus | null
  market: ListedShard[]
  networkOffers?: NetworkOffer[]
  marketBook?: MarketBook
  hubs?: HubCatalogEntry[]
  anchorPolicy?: AnchorPolicy
  ticker?: CommodityTickerResponse
  marketTape?: MarketTapeEvent[]
  economics?: EconomicsState
  reputation?: ReputationState
  distill?: DistillState
  microEarner?: MicroEarnerState
  autonomy?: {
    killSwitch?: boolean
    watchdog?: WatchdogStatus
    backup?: BackupStatus
    subscriptions?: {
      activeCount?: number
      totalRenewed?: number
      totalSlashed?: number
    }
  }
  net: {
    hosts: Host[]
    seeds: string[]
    slots: Record<string, number> | null
    boot: string | null
    push: string | null
    peers?: PeerInfo[]
    bounties?: BountyInfo[]
    liquidity?: {
      fillRate: number
      medianTimeToOfferMs: number
      zeroRate: number
      hubSupplyShare: number
      organicSellers: number
      activePeers: number
      sseWakes: number
      pollWakes: number
      bboxWakes: number
    } | null
    unmatchedWants?: UnmatchedWant[]
    withholdings?: WithholdingWarning[]
  }
  automation: {
    pending: PendingApproval[]
    standingOrders?: StandingOrderSummary[]
    ops: AutomationOp[]
    deals?: DealFeedEntry[]
    rt: WorkflowRuntime
  } | null
  share: { enabled: boolean; url: string }
  accessAudit?: AccessAuditEntry[]
  keyLifecycle?: KeyLifecycleState
  governance?: import('./governance').GovernanceRuntimeConfig
  decisionChain?: DecisionChainEntry[]
  settings: {
    policies: PolicyRow[]
    hosts: { env: string[]; added: string[]; blocked: string[] }
  }
}

type DockClientHealth = 'verified' | 'configured' | 'skill_only' | 'needs_repair' | 'disabled' | 'ready' | 'not_detected'

export type DockClient = {
  id: string
  label: string
  tier: string
  tierLabel: string
  summary: string
  configPath: string
  detected: boolean
  binaryFound?: boolean
  docked: boolean
  requiresRestart?: boolean
  pluginManaged?: boolean
  health?: DockClientHealth | string
  configuredExe?: string
  issues?: string[]
  hooksEnabled?: boolean
  lastSeenAt?: number
  lastTool?: string
  calls?: number
  oneClick: boolean
  note?: string
}

export type PlaygroundTab = 'chat' | 'docks' | 'wire' | 'tools'

export type DockVerifyLayer = {
  name: 'config' | 'transport' | 'hooks' | 'live' | string
  status: 'pass' | 'warn' | 'fail' | 'waiting' | 'na' | string
  durationMs?: number
  detail: string
  output?: string
}

export type DockVerifyClientReport = {
  clientId: string
  label: string
  tierLabel: string
  overall: 'verified' | 'ready' | 'needs_repair' | 'waiting_app' | 'not_docked' | string
  detected: boolean
  docked: boolean
  oneClick: boolean
  requiresRestart?: boolean
  pluginManaged?: boolean
  configPath?: string
  configuredExe?: string
  issues?: string[]
  layers: DockVerifyLayer[]
  verifyPrompt: string
  lastSeenAt?: number
  lastTool?: string
  calls?: number
}

export type DockHookRunResult = {
  ok: boolean
  skipped?: boolean
  client: string
  hook: string
  exitCode: number
  durationMs: number
  validJson?: boolean
  detail: string
  stdout?: string
  stderr?: string
}

type HubFeeSummary = {
  prices?: Record<string, number>
}

export type HubCatalogEntry = {
  url: string
  name: string
  source: 'seed' | 'joined' | 'discovered' | 'blocked' | string
  connected: boolean
  reachable: boolean
  latencyMs: number
  network?: string
  networkMismatch?: boolean
  feePreset?: 'free' | 'termsroute' | string
  fees?: HubFeeSummary | null
  topics?: string[]
  replicas?: number
  peersCount?: number
  error?: string
}

export type BoxCatalogItem = {
  shard: string
  name: string
  version: string
  commitHash: string
  executionMode: string
  callPriceSats: number
  sellerPub: string
  bboxOffice?: string
  invokeUrl?: string
  unsealUrl?: string
  inputSchema?: unknown
  outputSchema?: unknown
  domains?: string[]
  updatedAt?: number
  hubUrl?: string
}

export type VerifiedSpan = {
  start: number
  end: number
  sourceIndex: number
  text?: string
}

export type CitedSource = {
  index: number
  shard: string
  seq: number
  label?: string
  path?: string
  snippet?: string
  matchedText?: string
  matchedQuote?: string
  settled?: boolean
  anchorTxid?: string
  blockHeight?: number
  rev?: number
  branch?: string
  origin?: 'authored' | 'bought'
  purchase?: PurchaseProvenance
  author?: string
  authorHandle?: string
  authorPub?: string
  authorVerified?: boolean
  modelId?: string
  createdAt?: number
}

export type PlaygroundToolTrace = {
  tool: string
  ms: number
  detail: string
}

export type PlaygroundRecalledFragment = {
  shard: string
  seq: number
  text: string
  origin?: 'authored' | 'bought'
  purchase?: PurchaseProvenance
  settled: boolean
  branch?: string
  rev?: number
  level?: number
  aorgKind?: AORGKind
}

export type PlaygroundTurn = {
  id: string
  question: string
  createdAt: number
  clientId: string
  clientLabel: string
  clientProtocol: string
  mode: 'local' | 'live-llm'
  modelLabel: string
  scope: 'all' | 'mine' | 'bought'
  callerClearance?: number
  allowUnanchored?: boolean
  hiddenByClearance?: number
  blockedUnanchored?: number
  proofMode?: ProofMode
  pinnedSnapshot?: boolean
  automatonSteps?: import('./governance').AutomatonStep[]
  derivationSteps?: import('./governance').DerivationStepView[]
  mcpApp?: {
    resourceUri: string
    mimeType: string
    toolName: string
  }
  grounded: boolean
  verdict: 'green' | 'amber' | 'red' | 'ungrounded' | string
  answer: string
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
  derivedVertex?: { shard: string; seq: number; aorgKind?: AORGKind }
  recalledFragments?: PlaygroundRecalledFragment[]
  toolTrace?: PlaygroundToolTrace[]
  error?: string
}

export type { Brc100Provider, Brc100WalletState } from './custodyZk'

export type VerifyReceiptPayload = {
  ok?: boolean
  kind?: 'memory' | 'box' | string
  verdict?: 'green' | 'amber' | 'red' | string
  reason?: string
  error?: string
  truthNote?: string
  receiptToken?: string
  citationsChecked?: number
  citationsMined?: number
  claimProofsVerified?: boolean | number
  premiseAncestorsVerified?: number
  trustReport?: TrustReportSummary
  verifiedSpans?: VerifiedSpan[]
  sources?: CitedSource[]
  zkAttestation?: import('./custodyZk').ZkAttestationResult | null
  receipt?: {
    answer?: string
    token?: string
    verifyUrl?: string
    modelId?: { provider?: string; release?: string }
    // Box receipt fields
    box?: string
    skill?: string
    version?: string
    commitHash?: string
    executionMode?: string
    inputSha256?: string
    outputSha256?: string
    output?: string
    paymentTxId?: string
    paidSats?: number
    sellerPub?: string
    timestamp?: number
  }
}

type ArcEndpointStatus = {
  name: string
  url: string
  healthy: boolean
  breakerOpen: boolean
  latencyMs: number
  lastBroadcastAt: number
}

export type HubTelemetryEntry = {
  url: string
  name: string
  provider: string
  source: 'seed' | 'joined' | 'discovered'
  connected: boolean
  reachable: boolean
  status: 'nominal' | 'degraded' | 'offline'
  latencyMs: number
  peersCount: number
  topics: string[]
  feePreset: 'free' | 'termsroute'
  gaspLagSec: number
  gaspErrorsTotal: number
  sponsorBalanceSats: number
  sponsorReserveFloorSats: number
  offersCount: number
  requestsCount: number
  toolsCount: number
  lastSyncAt: number
  lastProbedAt: number
}

export type TelemetrySnapshot = {
  collectedAt: number
  network: 'testnet' | 'main' | 'memory' | 'regtest'
  marketEnabled: boolean
  uptimeSeconds: number
  metrics: {
    memoriesTotal: number
    unanchoredFragments: number
    anchorsTotal: number
    pendingAnchors: number
    unsettledAnchors: number
    receiptsTotal: number
    feeBalanceSats: number
    walletUtxos: number
    spendGuardSpentSats: number
    spendGuardDailyCapSats: number
    workflowsAttached: number
    hubGaspLagSeconds: number
    hubGaspErrorsTotal: number
    spvTipAgeSeconds: number
    sponsorBalanceSats: number
    sponsorReserveFloorSats: number
    diskFreeBytes: number
    diskFreeRatio: number
    arcEndpointsTotal: number
    arcEndpointsHealthy: number
    arcEndpointsOpenBreaker: number
    sqliteWalBytes: number
  }
  hubs: HubTelemetryEntry[]
  arcEndpoints: ArcEndpointStatus[]
}

export type StageLens = 'playground' | 'memories' | 'market' | 'verify' | 'metrics'

export type UtilitySheet = 'none' | 'apps' | 'wallet' | 'settings'

export type ThreadNode =
  | { kind: 'fact'; shard: string; seq: number }
  | { kind: 'proof'; key: string; token?: string }
  | null

export type MemoryDeepLinkAction = 'edit' | 'diff' | 'test'

export type MemoryDeepLink = {
  shard: string
  seq?: number
  rev?: string
  receipt?: string
  cite?: number
  quote?: string
  action?: MemoryDeepLinkAction
  fromRev?: number
  toRev?: number
  nonce: number
}

export type MemoryBacklink = {
  shard: string
  seq: number
  snippet: string
  kind: 'wiki' | 'link'
}
