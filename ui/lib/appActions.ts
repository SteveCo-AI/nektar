import type { MarketTapeEvent, StageLens, State, UtilitySheet } from './types'
import type { ResolvedTheme, ThemePreference } from './theme'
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
        if (msg.event === 'dock_updated' || msg.event === 'dock_activity') {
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
  const ok = await deps.askConfirm('Forget memory', `Remove local text for this entry? Its time-stamp stays intact.`)
  if (!ok) return
  const r = await postJSON('/v1/tools/forget', { shard, seq })
  if (!r.ok) deps.showToast(r.data.error ?? `Forget failed (${r.status})`, true)
  else {
    deps.showToast('Local copy removed')
    await deps.load()
  }
}

export async function decideApprovalAction(id: string, approve: boolean, deps: AppActionDeps): Promise<void> {
  const r = await operatorFetch(
    'POST',
    `/v1/automation/approvals/${id}`,
    { approve },
    approve ? 'Approve pending trade' : 'Deny pending trade'
  )
  if (!r) return
  if (!r.ok) {
    const j = (await r.json().catch(() => ({}))) as { error?: string }
    deps.showToast(j.error ?? `Decision rejected (${r.status})`, true)
  } else {
    deps.showToast(approve ? 'Approved' : 'Denied')
    await deps.load()
  }
}

export function buildAppCommands(ctx: {
  s: State | null
  marketEnabled: boolean
  resolvedTheme: ResolvedTheme
  selectLens: (l: StageLens) => void
  openSheet: (sh: UtilitySheet) => void
  selectNotebook: (repo: string) => void
  setTheme: (next: ThemePreference) => void
}): AppCommandItem[] {
  const { s, marketEnabled, resolvedTheme } = ctx
  const items: AppCommandItem[] = [
    { id: 'l-playground', label: 'Playground · Test hooked AI & memory grounding', hint: 'View', run: () => ctx.selectLens('playground') },
    { id: 'l-memories', label: 'Memories · Knowledge, history & proofs', hint: 'View', run: () => ctx.selectLens('memories') },
    ...(marketEnabled ? [{ id: 'l-market', label: 'Market · Live quote book, My Shelf & hubs', hint: 'View', run: () => ctx.selectLens('market') }] : []),
    { id: 'l-verify', label: 'Verify · Inspect receipt or proof file', hint: 'View', run: () => ctx.selectLens('verify') },
    { id: 'l-metrics', label: 'Metrics & Telemetry · Hubs, BRC-88 GASP lag & alerts', hint: 'View', run: () => ctx.selectLens('metrics') },
    { id: 'sh-apps', label: 'Connected AI apps', hint: 'Sheet', run: () => ctx.openSheet('apps') },
    { id: 'sh-wallet', label: 'Wallet & safety limits', hint: 'Sheet', run: () => ctx.openSheet('wallet') },
    { id: 'sh-settings', label: 'Settings & network', hint: 'Sheet', run: () => ctx.openSheet('settings') },
    {
      id: 'theme-toggle',
      label: resolvedTheme === 'dark' ? 'Switch to Light theme' : 'Switch to Dark theme',
      hint: 'Theme',
      run: () => ctx.setTheme(resolvedTheme === 'dark' ? 'light' : 'dark')
    },
    {
      id: 'theme-system',
      label: 'Theme · Follow System appearance',
      hint: 'Theme',
      run: () => ctx.setTheme('system')
    },
    ...(s?.repos ?? []).slice(0, 12).map((r) => ({
      id: `nb:${r.repo}`,
      label: `Filter notebook: ${r.repo}`,
      hint: `${r.fragmentCount || r.commitCount} items`,
      run: () => ctx.selectNotebook(r.repo)
    }))
  ]
  return items
}
