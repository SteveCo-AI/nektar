export type Brc100Provider = 'BSV Desktop' | 'Metanet Desktop' | 'Embedded BRC-100' | null

export interface Brc100WalletState {
  custodyMode: 'brc100-readonly' | 'embedded' | string
  connected: boolean
  provider: Brc100Provider
  endpoint: string
  identityPubKey: string | null
  walletNetwork: 'testnet' | 'main' | null
  networkMatched: boolean
  readOnlySats: number
  confirmedSats: number
  lastConnectedAt?: number | null
}

interface Gear1PlonkStatus {
  scheme: 'BN254 PLONK' | string
  experimental?: boolean
  enabled?: boolean
  srsMode: 'dev' | 'universal-production' | string
  srsSha256: string
  circuits: string[]
  mainnetAllowed: boolean
  auditStatus: 'unaudited' | 'audited' | string
}

interface Gear2Groth16Status {
  scheme: 'BN254 Groth16 (5-input)' | string
  experimental?: boolean
  enabled?: boolean
  vkMode: 'dev' | 'ceremony-production' | string
  ceremonyContributors: number
  requiredContributors: number
  covenantName: 'NektarGrothClaim' | string
  mainnetAllowed: boolean
  auditStatus: 'unaudited' | 'audited' | string
}

export interface ZkReadinessState {
  network: 'testnet' | 'main' | string
  experimental?: boolean
  enabled?: boolean
  externalAuditCompleted: boolean
  requireAuditedProductionZk: boolean
  gear1Plonk: Gear1PlonkStatus
  gear2Groth16: Gear2Groth16Status
}

export interface ZkAttestationResult {
  zkTier: 'gear1_plonk' | 'gear2_groth16' | string
  experimental?: boolean
  zkScheme: string
  zkCircuitId: string
  zkProofCommit: string
  keysetMode: 'dev' | 'production-ceremony' | string
  auditStatus: 'unaudited' | 'audited' | string
  ceremonyContributors?: number
  requiredContributors?: number
  covenantName?: string
  zkAttested: true
  mainnetEligible: boolean
  policyAllowed: boolean
  trustQualifier: string
  policyNote: string
}

interface Brc100GateCheck {
  allowed: boolean
  code?: 'BRC100_DISCONNECTED' | 'BRC100_NETWORK_MISMATCH'
  reason?: string
}

function normalizeNet(net: string | null | undefined): 'testnet' | 'main' | null {
  if (!net) return null
  const low = net.trim().toLowerCase()
  if (low === 'main' || low === 'mainnet') return 'main'
  if (low === 'test' || low === 'testnet' || low === 'memory' || low === 'regtest') return 'testnet'
  return null
}

export function canSignWithBrc100(
  brc100: Pick<Brc100WalletState, 'connected' | 'walletNetwork' | 'networkMatched'> | null | undefined,
  activeNetwork?: string
): Brc100GateCheck {
  if (!brc100 || !brc100.connected) {
    return {
      allowed: false,
      code: 'BRC100_DISCONNECTED',
      reason: 'BRC-100 Wallet required to sign — connect to approve transactions.'
    }
  }
  const activeNorm = normalizeNet(activeNetwork)
  const walletNorm = normalizeNet(brc100.walletNetwork)
  const matched = activeNorm && walletNorm ? activeNorm === walletNorm : Boolean(brc100.networkMatched)
  if (!matched) {
    return {
      allowed: false,
      code: 'BRC100_NETWORK_MISMATCH',
      reason: `BRC-100 network mismatch (wallet: ${walletNorm ?? 'unknown'}, node: ${activeNorm ?? 'unknown'}). Switch wallet network to sign.`
    }
  }
  return { allowed: true }
}
