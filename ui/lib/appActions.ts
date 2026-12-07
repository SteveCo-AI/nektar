import type { MarketTapeEvent, NavTab, State } from './types'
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
  focusMarket: (mode: 'buy' | 'sell' | 'box') => void
  setTab: (t: NavTab) => void
  openMemoriesTab: (listTab: 'memories' | 'receipts') => void
  openWalletReceive: () => void
  openSettingsSection: (sub: 'general' | 'embeddings' | 'hubs') => void
  openMemoryRepo: (repo: string) => void
}): AppCommandItem[] {
  const { s } = ctx
  const marketOn = Boolean(s?.marketEnabled)
  const items: AppCommandItem[] = [
    { id: 'memories', label: 'Memories · Audit trail & remember', hint: 'Workspace', run: () => ctx.openMemoriesTab('memories') },
    { id: 'receipts', label: 'Receipts · Grounded answers & verify', hint: 'Workspace', run: () => ctx.openMemoriesTab('receipts') },
    { id: 'apps', label: 'Connect · AI apps, MCP & proxy', hint: 'Claude, Cursor, Codex…', run: () => ctx.setTab('apps') },
    ...(marketOn
      ? [
          { id: 'buy', label: 'Buy a verified Capsule', hint: 'Market', run: () => ctx.focusMarket('buy') },
          { id: 'sell', label: 'Sell a verified Capsule', hint: 'Market', run: () => ctx.focusMarket('sell') },
          { id: 'box', label: 'Run a pay-per-call WASM Box', hint: 'Market', run: () => ctx.focusMarket('box') }
        ]
      : []),
    { id: 'wallet', label: marketOn ? 'Wallet & Spending Guardrails' : 'Wallet & Anchor Fee Guard', hint: 'Fuel', run: () => ctx.setTab('wallet') },
    { id: 'deposit', label: 'Deposit / Receive BSV (QR, address, TxID)', hint: 'Wallet', run: ctx.openWalletReceive },
    { id: 'embeddings', label: 'Semantic Recall (Ollama / Embeddings)', hint: 'Settings', run: () => ctx.openSettingsSection('embeddings') },
    {
      id: 'hubs',
      label: marketOn ? 'Discovery Hubs & Diagnostics' : 'Developer Diagnostics',
      hint: 'Settings',
      run: () => ctx.openSettingsSection('hubs')
    },
    { id: 'settings', label: 'Settings, Network Switchboard & Backups', hint: 'Settings', run: () => ctx.openSettingsSection('general') },
    { id: 'docs', label: 'CLI & MCP Reference Docs ↗', hint: 'nektar.run', run: () => window.open('https://nektar.run/docs/', '_blank', 'noreferrer') },
    ...(s?.repos ?? []).map((r) => ({
      id: `repo:${r.repo}`,
      label: `Open Memory: ${r.repo}`,
      hint: `${r.commitCount} rev`,
      run: () => ctx.openMemoryRepo(r.repo)
    }))
  ]
  return items
}
