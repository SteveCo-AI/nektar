import type { MarketTapeEvent, NavTab, RoleMode, State } from './types'
import { fmtSats } from './format'
import { operatorFetch, postJSON } from './api'

export function createAppEventSource(handlers: {
  onLiveChange: (live: boolean) => void
  onPulse: (event: string, tape?: MarketTapeEvent) => void
  onScheduleLoad: () => void
  onDockEvent?: () => void
}): EventSource {
  let hadDisconnect = false
  const es = new EventSource('/events')
  es.onopen = () => {
    handlers.onLiveChange(true)
    if (hadDisconnect) {
      hadDisconnect = false
      handlers.onScheduleLoad()
      handlers.onDockEvent?.()
    }
  }
  es.onmessage = (ev) => {
    try {
      const msg = JSON.parse(ev.data) as { event?: string; tape?: MarketTapeEvent }
      if (msg.event && msg.event !== 'connected') {
        handlers.onPulse(msg.event, msg.tape)
        handlers.onScheduleLoad()
        if (msg.event === 'dock_updated') {
          handlers.onDockEvent?.()
        }
      }
    } catch {
      handlers.onScheduleLoad()
    }
  }
  es.onerror = () => {
    hadDisconnect = true
    handlers.onLiveChange(false)
  }
  return es
}

export interface AppActionDeps {
  showToast: (msg: string, isErr?: boolean) => void
  askConfirm: (title: string, detail: string) => Promise<boolean>
  load: () => Promise<void>
}

export interface AppCommandItem {
  id: string
  label: string
  hint: string
  run: () => void
}

export async function requestFaucetAction(deps: AppActionDeps): Promise<void> {
  const r = await fetch('/v1/onboard/faucet', { method: 'POST' })
  const j = (await r.json().catch(() => ({}))) as { sats?: number; error?: string }
  if (!r.ok) {
    deps.showToast(j.error ?? `Faucet failed (${r.status})`, true)
    return
  }
  deps.showToast(`Received +${fmtSats(j.sats ?? 2000)} test sats`)
  await deps.load()
}

export async function approveStarterPolicyAction(network: string | undefined, deps: AppActionDeps): Promise<void> {
  const body: Record<string, unknown> = { preset: 'both' }
  if (network === 'main') {
    const ok = await deps.askConfirm('Mainnet Trading Policy', 'Approve starter Buyer + Seller policy using real BSV?')
    if (!ok) return
    body.confirm = 'I_UNDERSTAND'
  }
  const r = await operatorFetch('POST', '/v1/onboard/policy-preset', body, 'Approve starter trading policy')
  if (!r) return
  const j = (await r.json().catch(() => ({}))) as { policyId?: string; error?: string }
  if (!r.ok) deps.showToast(j.error ?? `Approval failed (${r.status})`, true)
  else {
    deps.showToast('Trading policy enabled')
    await deps.load()
  }
}

export async function forgetMemoryAction(shard: string, seq: number, deps: AppActionDeps): Promise<void> {
  const ok = await deps.askConfirm('Forget memory entry', `Erase local plaintext of ${shard} (#${seq})? Its on-chain hash stays intact.`)
  if (!ok) return
  const r = await postJSON('/v1/tools/forget', { shard, seq })
  if (!r.ok) deps.showToast(r.data.error ?? `Forget failed (${r.status})`, true)
  else {
    deps.showToast(`Removed local entry from ${shard}`)
    await deps.load()
  }
}

export async function decideApprovalAction(id: string, approve: boolean, deps: AppActionDeps): Promise<void> {
  const r = await operatorFetch(
    'POST',
    `/v1/automation/approvals/${id}`,
    { approve },
    approve ? 'Approve pending market deal' : 'Deny pending market deal'
  )
  if (!r) return
  if (!r.ok) {
    const j = (await r.json().catch(() => ({}))) as { error?: string }
    deps.showToast(j.error ?? `Decision rejected (${r.status})`, true)
  } else {
    deps.showToast(approve ? 'Deal approved' : 'Deal denied')
    await deps.load()
  }
}

export function buildAppCommands(ctx: {
  s: State | null
  roleMode: RoleMode
  setRoleMode: (m: RoleMode) => void
  focusMarket: (mode: 'buy' | 'sell' | 'box') => void
  setTab: (t: NavTab) => void
  openHubs: () => void
  openSystem: () => void
  openMemoryRepo: (repo: string) => void
  requestFaucet: () => void
  approveStarterPolicy: () => void
}): AppCommandItem[] {
  const { s, roleMode } = ctx
  return [
    { id: 'overview', label: 'Overview · Live Nektar Core', hint: 'Workspace', run: () => ctx.setTab('overview') },
    { id: 'memories', label: 'Memories & Receipts', hint: 'Ask, save, import & verify', run: () => ctx.setTab('memories') },
    { id: 'apps', label: 'AI Apps (Dock, Proxy, MCP)', hint: 'Connect Claude, Cursor, Codex…', run: () => ctx.setTab('apps') },
    { id: 'commands', label: 'CLI Commands Reference', hint: 'Copy node-aware commands', run: () => ctx.setTab('commands') },
    {
      id: 'role-toggle',
      label: roleMode === 'ai' ? 'Switch to Operator mode' : 'Switch to AI User mode',
      hint: 'Workspace focus',
      run: () => ctx.setRoleMode(roleMode === 'ai' ? 'operator' : 'ai')
    },
    { id: 'buy', label: 'Buy a verified Capsule', hint: 'Market', run: () => ctx.focusMarket('buy') },
    { id: 'sell', label: 'Sell a verified Capsule', hint: 'Market', run: () => ctx.focusMarket('sell') },
    { id: 'box', label: 'Run a pay-per-call WASM Box', hint: 'Market', run: () => ctx.focusMarket('box') },
    { id: 'wallet', label: 'Wallet & Spending Limits', hint: 'Economy', run: () => ctx.setTab('wallet') },
    { id: 'system', label: 'System health & encrypted backups', hint: 'System', run: ctx.openSystem },
    { id: 'hubs', label: 'Discovery Hubs (optional)', hint: 'Infra', run: ctx.openHubs },
    ...(s?.repos ?? []).map((r) => ({
      id: `repo:${r.repo}`,
      label: `Open Memory: ${r.repo}`,
      hint: `${r.commitCount} rev`,
      run: () => ctx.openMemoryRepo(r.repo)
    })),
    ...(s?.network === 'testnet'
      ? [{ id: 'faucet', label: 'Claim free Testnet sats', hint: 'Faucet', run: ctx.requestFaucet }]
      : []),
    { id: 'policy', label: 'Enable starter trading limits', hint: 'Wallet', run: ctx.approveStarterPolicy }
  ]
}
