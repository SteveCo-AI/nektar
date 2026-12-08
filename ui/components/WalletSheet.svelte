<script lang="ts">
  import { onMount } from 'svelte'
  import type { State } from '../lib/types'
  import { operatorFetch } from '../lib/api'
  import { fmtCompactSats, fmtSats, shortHash } from '../lib/format'

  interface WalletAction {
    txid?: string
    satoshis?: number
    status?: string
    description?: string
    isOutgoing?: boolean
    labels?: string[]
  }

  interface Props {
    s: State
    marketEnabled: boolean
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
  }

  let { s, marketEnabled, onRefresh, onToast, onConfirm }: Props = $props()

  let mode = $state<'none' | 'receive' | 'send'>('none')
  let busy = $state(false)
  let actions = $state<WalletAction[]>([])
  let qrSvg = $state('')
  let importTx = $state('')
  let sendTo = $state('')
  let sendAmt = $state('')
  let showTech = $state(false)

  // Safety guardrail presets (Market mode)
  let profile = $state<'secure' | 'standard' | 'easy'>('standard')
  let maxPerDeal = $state('2000')
  let maxPerDay = $state('20000')

  const isDesktop = $derived((s.treasury.walletMode ?? 'embedded') === 'client')
  const killSwitchOn = $derived(Boolean(s.autonomy?.killSwitch))
  const activePolicies = $derived((s.settings?.policies ?? []).filter((p) => p.active && !p.revokedAt))

  async function loadActions() {
    try {
      const r = await fetch('/v1/wallet/actions?limit=25')
      if (r.ok) {
        const j = (await r.json()) as { actions?: WalletAction[] }
        actions = j.actions ?? []
      }
    } catch {}
  }

  async function loadQR() {
    try {
      const r = await fetch('/v1/wallet/qr?mode=address&format=json')
      if (r.ok) {
        const j = (await r.json()) as { svg?: string }
        qrSvg = j.svg ?? ''
      }
    } catch {}
  }

  onMount(() => {
    void loadActions()
  })

  async function syncDeposits() {
    busy = true
    try {
      const r = await fetch('/v1/wallet/sync', { method: 'POST' })
      const j = (await r.json().catch(() => ({}))) as { added?: number; error?: string }
      if (!r.ok) {
        onToast(j.error ?? 'Check failed', true)
        return
      }
      onToast((j.added ?? 0) > 0 ? `Added ${j.added} new deposit(s)` : 'Balance is up to date')
      await onRefresh()
      await loadActions()
    } finally {
      busy = false
    }
  }

  async function importTxOrBeef() {
    const val = importTx.trim()
    if (!val || busy) return
    busy = true
    try {
      const payload = /^[0-9a-fA-F]{64}$/.test(val) ? { txid: val } : { beefHex: val }
      const r = await fetch('/v1/wallet/import', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify(payload)
      })
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok) {
        onToast(j.error ?? 'Import failed', true)
        return
      }
      importTx = ''
      onToast('Deposit imported')
      await onRefresh()
      await loadActions()
    } finally {
      busy = false
    }
  }

  async function sendFunds(e?: Event) {
    e?.preventDefault()
    const to = sendTo.trim()
    const sats = parseInt(sendAmt, 10) || 0
    if (!to || sats <= 0 || busy) return
    if (s.network === 'main' || s.network === 'mainnet') {
      const ok = await onConfirm('Send funds', `Send ${fmtSats(sats)} sats to ${shortHash(to, 10, 8)}?`)
      if (!ok) return
    }
    busy = true
    try {
      const r = await operatorFetch(
        'POST',
        '/v1/wallet/send',
        { to, satoshis: sats, ...(s.network === 'main' ? { confirm: 'I_UNDERSTAND' } : {}) },
        'Send funds'
      )
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok) {
        onToast(j.error ?? 'Send failed', true)
        return
      }
      sendTo = ''
      sendAmt = ''
      mode = 'none'
      onToast('Sent')
      await onRefresh()
      await loadActions()
    } finally {
      busy = false
    }
  }

  function pickPreset(p: 'secure' | 'standard' | 'easy') {
    profile = p
    if (p === 'secure') {
      maxPerDeal = '250'
      maxPerDay = '2000'
    } else if (p === 'standard') {
      maxPerDeal = '2000'
      maxPerDay = '20000'
    } else {
      maxPerDeal = '5000'
      maxPerDay = '50000'
    }
  }

  async function saveLimits() {
    busy = true
    try {
      const body: Record<string, unknown> = {
        preset: profile === 'secure' ? 'buyer' : 'both',
        profile,
        maxPerDeal: Math.max(1, parseInt(maxPerDeal, 10) || 2000),
        maxPerDay: Math.max(1, parseInt(maxPerDay, 10) || 20000),
        zeroConfMax: profile === 'secure' ? 0 : 1000
      }
      if (s.network === 'main') {
        const ok = await onConfirm('Update spending limits', `Allow up to ${body.maxPerDeal} sats/deal and ${body.maxPerDay} sats/day?`)
        if (!ok) return
        body.confirm = 'I_UNDERSTAND'
      }
      const r = await operatorFetch('POST', '/v1/policies', body, 'Save safety limits')
      if (r && r.ok) {
        onToast('Safety limits saved')
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function toggleKill() {
    const next = !killSwitchOn
    const r = await operatorFetch('POST', '/v1/automation/kill', { enabled: next }, next ? 'Pause trading' : 'Resume trading')
    if (r && r.ok) {
      onToast(next ? 'Trading paused' : 'Trading resumed')
      await onRefresh()
    }
  }

  async function copyAddr() {
    if (!s.treasury.address) return
    await navigator.clipboard.writeText(s.treasury.address).catch(() => {})
    onToast('Address copied')
  }

  const visibleActions = $derived(
    actions.filter((a) => {
      const d = (a.description ?? '').toLowerCase()
      return !d.includes('fuel fan-out') && !d.includes('fuel pool')
    })
  )
</script>

<div class="sheet-body">
  <div class="bal-block">
    <span class="mut sm">{isDesktop ? 'Connected Desktop Wallet' : 'Available balance'}</span>
    <div class="bal num">{fmtSats(s.treasury.sats)} <small>sats</small></div>
    {#if s.receipts.earned > 0}
      <span class="ok sm num">+{fmtSats(s.receipts.earned)} earned</span>
    {/if}

    <div class="acts">
      {#if !isDesktop}
        <button
          type="button"
          class={mode === 'receive' ? 'btn-pri' : 'btn-ghost'}
          onclick={() => {
            mode = mode === 'receive' ? 'none' : 'receive'
            if (mode === 'receive' && !qrSvg) void loadQR()
          }}
        >
          Add funds
        </button>
        <button
          type="button"
          class={mode === 'send' ? 'btn-pri' : 'btn-ghost'}
          onclick={() => (mode = mode === 'send' ? 'none' : 'send')}
        >
          Send
        </button>
      {/if}
      <button type="button" class="btn-ghost" disabled={busy} onclick={() => void syncDeposits()}>
        {busy ? 'Checking…' : 'Refresh'}
      </button>
    </div>
  </div>

  {#if mode === 'receive' && s.treasury.address}
    <div class="sub-card">
      {#if qrSvg}
        <div class="qr-box">{@html qrSvg}</div>
      {/if}
      <div class="addr-row">
        <code class="mono sm">{shortHash(s.treasury.address, 14, 10)}</code>
        <button type="button" class="link-btn" onclick={() => void copyAddr()}>Copy address</button>
      </div>
      <div class="inline-row">
        <input type="text" class="in" bind:value={importTx} placeholder="Optional: paste TxID to import…" />
        <button type="button" class="btn-ghost" disabled={busy || !importTx.trim()} onclick={() => void importTxOrBeef()}>Import</button>
      </div>
    </div>
  {/if}

  {#if mode === 'send'}
    <form class="sub-card" onsubmit={sendFunds}>
      <input type="text" class="in" bind:value={sendTo} placeholder="Destination address" />
      <div class="inline-row">
        <input type="number" min="1" class="in" bind:value={sendAmt} placeholder="Amount (sats)" />
        <button type="submit" class="btn-pri" disabled={busy || !sendTo.trim() || !sendAmt}>Send</button>
      </div>
    </form>
  {/if}

  {#if marketEnabled}
    <div class="sec">
      <div class="sec-hd">
        <strong>Spending safety</strong>
        <button type="button" class="kill-link" class:paused={killSwitchOn} onclick={() => void toggleKill()}>
          {killSwitchOn ? 'Resume trading' : 'Pause all trading'}
        </button>
      </div>
      <div class="presets">
        <button type="button" class:on={profile === 'secure'} onclick={() => pickPreset('secure')}>Cautious</button>
        <button type="button" class:on={profile === 'standard'} onclick={() => pickPreset('standard')}>Balanced</button>
        <button type="button" class:on={profile === 'easy'} onclick={() => pickPreset('easy')}>Open</button>
      </div>
      <div class="cap-row">
        <label>
          <span class="mut sm">Max / deal</span>
          <input type="number" class="in num" bind:value={maxPerDeal} />
        </label>
        <label>
          <span class="mut sm">Max / day</span>
          <input type="number" class="in num" bind:value={maxPerDay} />
        </label>
      </div>
      <div class="sec-hd">
        <span class="mut sm">{activePolicies.length > 0 ? 'Guardrails active' : 'Manual approval mode'}</span>
        <button type="button" class="btn-pri" disabled={busy} onclick={() => void saveLimits()}>Save limits</button>
      </div>
    </div>
  {/if}

  <div class="sec">
    <strong>Recent activity</strong>
    {#if visibleActions.length === 0}
      <p class="mut sm">No wallet activity yet.</p>
    {:else}
      <div class="act-list">
        {#each visibleActions.slice(0, 12) as a, i (a.txid || i)}
          <div class="act-row">
            <span class="act-desc">{(a.description || (a.isOutgoing ? 'Sent' : 'Received')).replace(/\bAnchor shard\b/i, 'Time-stamp seal')}</span>
            <span class="num sm" class:ok={!a.isOutgoing}>
              {a.isOutgoing ? '-' : '+'}{fmtCompactSats(Math.abs(a.satoshis ?? 0))}
            </span>
          </div>
        {/each}
      </div>
    {/if}
  </div>

  <button type="button" class="fold-btn" onclick={() => (showTech = !showTech)}>
    {showTech ? 'Hide technical details ▾' : 'Technical details ▸'}
  </button>

  {#if showTech}
    <dl class="tech-kv mono">
      <dt>UTXOs</dt><dd>{s.treasury.utxos}</dd>
      <dt>Confirmed</dt><dd>{fmtSats(s.treasury.confirmedSats ?? 0)} sats</dd>
      {#if s.treasury.spendGuard}
        <dt>Spent today</dt><dd>{fmtSats(s.treasury.spendGuard.spentToday)} / {fmtSats(s.treasury.spendGuard.maxPerDay)} sats</dd>
      {/if}
    </dl>
  {/if}
</div>

<style>
  .sheet-body {
    display: flex;
    flex-direction: column;
    gap: 1.2rem;
  }
  .bal-block {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .bal {
    font-size: 30px;
    font-weight: 700;
    letter-spacing: -0.03em;
    line-height: 1.15;
  }
  .bal small {
    font-size: 14px;
    font-weight: 500;
    color: var(--mut);
  }
  .acts {
    display: flex;
    gap: 0.45rem;
    margin-top: 0.45rem;
    flex-wrap: wrap;
  }
  .sub-card {
    padding: 0.85rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .qr-box {
    width: 156px;
    height: 156px;
    margin: 0 auto;
    padding: 0.4rem;
    background: #fff;
    border-radius: 8px;
  }
  .qr-box :global(svg) {
    width: 100%;
    height: 100%;
    display: block;
  }
  .addr-row,
  .inline-row,
  .sec-hd {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
  }
  .sec {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
    padding-top: 0.9rem;
    border-top: 1px solid var(--line);
  }
  .presets {
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 0.35rem;
  }
  .presets button {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 0.42rem;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .presets button.on {
    border-color: var(--amber-line);
    color: var(--ink);
    background: var(--amber-soft);
    font-weight: 600;
  }
  .cap-row {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.55rem;
  }
  .cap-row label {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .in {
    width: 100%;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.65rem;
    font-size: var(--text-sm);
  }
  .act-list {
    display: flex;
    flex-direction: column;
  }
  .act-row {
    display: flex;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.5rem 0;
    border-bottom: 1px solid var(--line);
    font-size: var(--text-sm);
  }
  .act-desc {
    color: var(--ink2);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .kill-link {
    background: none;
    border: 0;
    padding: 0;
    color: var(--bad);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .kill-link.paused {
    color: var(--ok);
  }
  .btn-pri {
    background: var(--amber);
    color: #141110;
    border: 0;
    border-radius: 7px;
    padding: 0.4rem 0.85rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.38rem 0.78rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .link-btn,
  .fold-btn {
    background: none;
    border: 0;
    padding: 0;
    font-size: var(--text-sm);
    cursor: pointer;
    text-align: left;
  }
  .link-btn {
    color: var(--amber);
  }
  .fold-btn {
    color: var(--mut);
  }
  .tech-kv {
    margin: 0;
    padding: 0.65rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    display: grid;
    grid-template-columns: 95px minmax(0, 1fr);
    gap: 0.28rem 0.6rem;
    font-size: var(--text-sm);
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
  }
  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
  }
  .ok {
    color: var(--ok);
  }
</style>
