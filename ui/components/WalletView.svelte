<script lang="ts">
  import { onMount } from 'svelte'
  import type { PulseSignal, State } from '../lib/types'
  import { operatorFetch } from '../lib/api'
  import { fmtCompactSats, fmtSats, shortHash, sparklinePath } from '../lib/format'
  import WalletViewSheets, { type DesktopProbeState, type PendingExternalDeposit } from './WalletViewSheets.svelte'
  import WalletViewActivity, { type WalletAction } from './WalletViewActivity.svelte'

  interface Props {
    s: State
    marketEnabled?: boolean
    pulse?: PulseSignal | null
    openSheetRequest?: { sheet: 'receive'; seq: number } | null
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
  }

  let { s, marketEnabled = false, pulse = null, openSheetRequest = null, onRefresh, onToast, onConfirm }: Props = $props()

  type Sheet = 'none' | 'receive' | 'send' | 'desktop'
  let sheet = $state<Sheet>('none')
  let lastOpenSheetSeq = 0

  $effect(() => {
    if (openSheetRequest && openSheetRequest.seq !== lastOpenSheetSeq) {
      lastOpenSheetSeq = openSheetRequest.seq
      if (!isDesktopCustody) sheet = openSheetRequest.sheet
    }
  })
  let busy = $state(false)
  let actions = $state<WalletAction[]>([])
  let pendingExternal = $state<PendingExternalDeposit[]>([])
  let desktopProbe = $state<DesktopProbeState | null>(null)
  let desktopChecking = $state(false)
  let copiedInlineAddr = $state(false)
  let showRules = $state(false)
  let showAdvanced = $state(false)
  let lastPulseSeq = 0

  // Spending guardrail controls (Cost Beside Behavior) — canonical backend PolicyProfileDefaults
  let selectedProfile = $state<'easy' | 'standard' | 'secure'>('standard')
  let selectedRole = $state<'both' | 'seller' | 'buyer'>('both')
  let maxPerDeal = $state('2000')
  let maxPerDay = $state('20000')
  let zeroConfMax = $state('1000')
  let allowedTopics = $state('')
  let formDirty = $state(false)

  const spark = $derived(sparklinePath(s.receipts.amounts, 320, 40))
  const isDesktopCustody = $derived((s.treasury.walletMode ?? 'embedded') === 'client')
  const baskets = $derived(s.treasury.baskets ?? [])
  const totalBasketItems = $derived(s.treasury.basketItems ?? baskets.reduce((acc, b) => acc + b.count, 0))
  const totalBasketSats = $derived(s.treasury.basketLockedSats ?? baskets.reduce((acc, b) => acc + b.totalSats, 0))
  const killSwitchOn = $derived(Boolean(s.autonomy?.killSwitch))
  const activePolicies = $derived((s.settings?.policies ?? []).filter((p) => p.active && !p.revokedAt))

  type PolicyGroup = {
    key: string
    ids: string[]
    roles: string
    dealCap: number
    dayCap: number
    zcCap: number
    conf: string
    topics: string
  }

  // Deduplicate identical active rules so repeated saves never flood the UI.
  const uniquePolicies = $derived.by((): PolicyGroup[] => {
    const map = new Map<string, PolicyGroup>()
    for (const p of activePolicies) {
      const roles = (p.policy?.roles ?? []).join(' + ') || 'Active rule'
      const dealCap = policyLimit(p.policy?.limits, 'maxPerDeal', 'max_sats_per_deal')
      const dayCap = policyLimit(p.policy?.limits, 'maxPerDay', 'max_sats_per_day')
      const zcCap = policyLimit(p.policy?.limits, 'zeroConfMax', 'zero_conf_max_sats')
      const conf = policyConfidencePct(p.policy?.aiMatching)
      const topics = p.policy?.domains?.length ? p.policy.domains.join(', ') : 'Any'
      const key = `${roles}|${dealCap}|${dayCap}|${zcCap}|${conf}|${topics}`
      const existing = map.get(key)
      if (existing) existing.ids.push(p.policyId)
      else map.set(key, { key, ids: [p.policyId], roles, dealCap, dayCap, zcCap, conf, topics })
    }
    return Array.from(map.values())
  })

  function policyLimit(limits: Record<string, number> | undefined, camel: string, snake: string): number {
    if (!limits) return 0
    return limits[camel] ?? limits[snake] ?? 0
  }

  function policyConfidencePct(ai: Record<string, unknown> | undefined): string {
    if (!ai) return ''
    const bp = Number(ai.minConfidenceBp ?? ai.min_confidence_bp ?? 0)
    if (!bp) return ''
    return `${(bp / 100).toFixed(0)}%`
  }

  // Hydrate editable inputs from the currently active policy when not manually edited.
  $effect(() => {
    if (formDirty || activePolicies.length === 0) return
    const p = activePolicies[0]
    const lim = p.policy?.limits
    const deal = policyLimit(lim, 'maxPerDeal', 'max_sats_per_deal')
    const day = policyLimit(lim, 'maxPerDay', 'max_sats_per_day')
    const zc = policyLimit(lim, 'zeroConfMax', 'zero_conf_max_sats')
    if (deal > 0) maxPerDeal = String(deal)
    if (day > 0) maxPerDay = String(day)
    zeroConfMax = String(zc)
    allowedTopics = (p.policy?.domains ?? []).join(', ')
    const roles = (p.policy?.roles ?? []).map((r) => r.toLowerCase())
    if (roles.includes('buyer') && roles.includes('seller')) selectedRole = 'both'
    else if (roles.includes('seller')) selectedRole = 'seller'
    else if (roles.includes('buyer')) selectedRole = 'buyer'
    if (deal <= 250) selectedProfile = 'secure'
    else if (deal >= 5000) selectedProfile = 'easy'
    else selectedProfile = 'standard'
  })

  async function loadActions() {
    try {
      const r = await fetch('/v1/wallet/actions?limit=40')
      if (r.ok) {
        const j = (await r.json()) as { actions?: WalletAction[] }
        actions = j.actions ?? []
      }
    } catch {}
  }

  async function probeDesktop() {
    desktopChecking = true
    try {
      const r = await fetch('/v1/wallet/desktop')
      if (r.ok) {
        const j = (await r.json()) as { desktop?: DesktopProbeState }
        desktopProbe = j.desktop ?? null
      }
    } catch {
      desktopProbe = null
    } finally {
      desktopChecking = false
    }
  }

  async function refreshAll() {
    await onRefresh()
    await loadActions()
  }

  const desktopNetworkMismatch = $derived.by(() => {
    if (!desktopProbe?.available || !desktopProbe.network) return false
    const dtNet = desktopProbe.network.toLowerCase()
    const myNet = s.network.toLowerCase()
    return (dtNet === 'main' || dtNet === 'mainnet') !== (myNet === 'main' || myNet === 'mainnet')
  })

  onMount(() => {
    void loadActions()
    if (!isDesktopCustody) {
      void probeDesktop().then(() => {
        if (s.treasury.sats === 0 && sheet === 'none') {
          const dtNet = (desktopProbe?.network ?? '').toLowerCase()
          const myNet = s.network.toLowerCase()
          const matches = (dtNet === 'main' || dtNet === 'mainnet') === (myNet === 'main' || myNet === 'mainnet')
          sheet = desktopProbe?.available && (!dtNet || matches) ? 'desktop' : 'receive'
        }
      })
    }
  })

  $effect(() => {
    if (!pulse || pulse.seq === lastPulseSeq) return
    lastPulseSeq = pulse.seq
    void loadActions()
  })

  async function copyInlineAddr() {
    if (!s.treasury.address) return
    await navigator.clipboard.writeText(s.treasury.address).catch(() => {})
    copiedInlineAddr = true
    onToast('Deposit address copied')
    setTimeout(() => (copiedInlineAddr = false), 1500)
  }

  async function syncWallet(silent = false) {
    if (!silent) busy = true
    try {
      const r = await fetch('/v1/wallet/sync', { method: 'POST' })
      const j = (await r.json().catch(() => ({}))) as {
        added?: number
        balanceSats?: number
        pendingExternal?: PendingExternalDeposit[]
        error?: string
      }
      if (!r.ok) {
        if (!silent) onToast(j.error ?? `Sync failed (${r.status})`, true)
        return
      }
      pendingExternal = j.pendingExternal ?? []
      const added = j.added ?? 0
      if (added > 0) {
        onToast(`+${added} deposit output${added === 1 ? '' : 's'} internalized ✓`)
        await refreshAll()
      } else if (!silent) {
        if (pendingExternal.length > 0) {
          const sum = pendingExternal.reduce((acc, p) => acc + (p.sats || 0), 0)
          onToast(`Detected +${fmtSats(sum)} sats on-chain · awaiting confirmation / proof`)
        } else {
          onToast('Wallet synced · no new deposits yet')
        }
        await refreshAll()
      }
    } finally {
      if (!silent) busy = false
    }
  }

  function pickPreset(p: 'easy' | 'standard' | 'secure') {
    selectedProfile = p
    formDirty = true
    if (p === 'secure') {
      selectedRole = 'buyer'
      maxPerDeal = '250'
      maxPerDay = '2000'
      zeroConfMax = '0'
    } else if (p === 'standard') {
      selectedRole = 'both'
      maxPerDeal = '2000'
      maxPerDay = '20000'
      zeroConfMax = '1000'
    } else {
      selectedRole = 'both'
      maxPerDeal = '5000'
      maxPerDay = '50000'
      zeroConfMax = '2500'
    }
  }

  async function saveLimits() {
    busy = true
    try {
      const zcVal = Math.max(0, parseInt(zeroConfMax, 10) || 0)
      const body: Record<string, unknown> = {
        preset: selectedRole,
        profile: selectedProfile,
        maxPerDeal: Math.max(1, parseInt(maxPerDeal, 10) || 2000),
        maxPerDay: Math.max(1, parseInt(maxPerDay, 10) || 20000),
        zeroConfMax: zcVal
      }
      const doms = allowedTopics
        .split(',')
        .map((x) => x.trim())
        .filter(Boolean)
      if (doms.length) body.domains = doms
      if (s.network === 'main') {
        const ok = await onConfirm(
          'Update Mainnet limits',
          `Allow autonomous ${selectedRole} trades up to ${body.maxPerDeal} sats/deal, ${body.maxPerDay} sats/day, and ${zcVal} sats 0-conf on Mainnet?`
        )
        if (!ok) return
        body.confirm = 'I_UNDERSTAND'
      }
      const r = await operatorFetch('POST', '/v1/policies', body, 'Save spending guardrails')
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok) onToast(j.error ?? `Could not save limits (${r.status})`, true)
      else {
        formDirty = false
        onToast('Spending limits saved')
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }

  async function toggleKillSwitch() {
    const next = !killSwitchOn
    const r = await operatorFetch('POST', '/v1/automation/kill', { enabled: next }, next ? 'Pause autonomous trading' : 'Resume autonomous trading')
    if (r && r.ok) {
      onToast(next ? 'Autonomous trading paused' : 'Autonomous trading resumed')
      await onRefresh()
    }
  }

  async function revokePolicyGroup(ids: string[]) {
    busy = true
    try {
      let revoked = 0
      for (const id of ids) {
        const r = await operatorFetch('DELETE', `/v1/policies/${encodeURIComponent(id)}`, undefined, 'Revoke spending rule')
        if (!r) return
        if (r.ok) revoked += 1
      }
      if (revoked > 0) {
        onToast(revoked === 1 ? 'Rule revoked' : `${revoked} duplicate rules revoked`)
        await onRefresh()
      }
    } finally {
      busy = false
    }
  }
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>{marketEnabled ? 'Wallet & Limits' : 'Wallet'}</h1>
      <p class="sub">
        {marketEnabled
          ? 'Balance, funding, and autonomous spending guardrails in one place.'
          : 'BSV anchoring fuel, deposits, and daily fee guard for automatic batch anchoring.'}
      </p>
    </div>
    {#if marketEnabled}
      <button type="button" class="kill-btn" class:paused={killSwitchOn} onclick={() => void toggleKillSwitch()}>
        {killSwitchOn ? 'Resume trading' : 'Pause all trading'}
      </button>
    {/if}
  </header>

  <div class="grid">
    <div class="left-col">
      <!-- Balance Card -->
      <section class="panel balance-panel">
        {#if isDesktopCustody}
          <span class="net-tag ok">BSV Desktop custody (:3321)</span>
          <div class="bal num">{totalBasketItems}</div>
          <div class="unit">on-chain assets · {fmtSats(totalBasketSats)} locked sats</div>
        {:else}
          <span class="net-tag" class:ok={s.network === 'main'} class:amber={s.network !== 'main'}>
            {s.network === 'main' ? 'BSV Mainnet' : s.network === 'testnet' ? 'BSV Testnet' : s.network}
          </span>
          <div class="bal num">{fmtSats(s.treasury.sats)}</div>
          <div class="unit">
            spendable sats
            {#if s.receipts.earned > 0} · <span class="ok">+{fmtSats(s.receipts.earned)} earned</span>{/if}
          </div>
        {/if}

        {#if spark.line}
          <svg viewBox="0 0 320 40" class="spark" preserveAspectRatio="none">
            <path d={spark.fill} fill="rgb(52 211 153 / 12%)" />
            <path d={spark.line} fill="none" stroke="var(--ok)" stroke-width="1.8" stroke-linejoin="round" />
          </svg>
        {/if}

        {#if !isDesktopCustody && s.treasury.address && sheet !== 'receive'}
          <div class="deposit-box">
            <span class="dep-lbl">Deposit address ({s.network === 'main' ? 'BSV Mainnet' : 'BSV Testnet'})</span>
            <div class="dep-row">
              <code class="mono">{s.treasury.address}</code>
              <button type="button" class="dep-copy" onclick={copyInlineAddr}>
                {copiedInlineAddr ? 'Copied ✓' : 'Copy'}
              </button>
            </div>
          </div>
        {/if}

        <div class="act-bar">
          {#if !isDesktopCustody}
            <button
              type="button"
              class:btn-pri={s.treasury.sats === 0}
              class:btn-sec={s.treasury.sats > 0}
              class="sm"
              class:on={sheet === 'receive'}
              onclick={() => (sheet = sheet === 'receive' ? 'none' : 'receive')}
            >
              {s.treasury.sats === 0 ? 'Receive / Import' : 'Receive'}
            </button>
            <button type="button" class="btn-sec sm" class:on={sheet === 'send'} onclick={() => (sheet = sheet === 'send' ? 'none' : 'send')}>Send</button>
            <button
              type="button"
              class="btn-sec sm desktop-btn"
              class:on={sheet === 'desktop'}
              onclick={() => {
                sheet = sheet === 'desktop' ? 'none' : 'desktop'
                if (sheet === 'desktop') void probeDesktop()
              }}
            >
              BSV Desktop
              {#if desktopProbe?.available}
                <span
                  class="dt-dot"
                  class:warn={desktopNetworkMismatch}
                  aria-label={desktopNetworkMismatch ? 'BSV Desktop network mismatch' : 'BSV Desktop connected'}
                ></span>
              {/if}
            </button>
          {/if}
          <button type="button" class="btn-sec sm" onclick={() => void syncWallet(false)} disabled={busy}>{busy ? 'Checking…' : 'Check deposits'}</button>
        </div>

        {#if pendingExternal.length > 0}
          <div class="pending-box">
            {#each pendingExternal as p (p.txid + ':' + p.vout)}
              <div class="pending-item">
                <strong class="amber">+{fmtSats(p.sats)} sats detected</strong>
                <span class="mono mut">{shortHash(p.txid, 10, 6)}</span>
                <span class="mut sm-txt">{p.reason}</span>
              </div>
            {/each}
          </div>
        {/if}
      </section>

      <WalletViewSheets
        {s}
        {sheet}
        {busy}
        {desktopProbe}
        {desktopChecking}
        onSelectSheet={(next) => {
          sheet = next
          if (next === 'desktop') void probeDesktop()
        }}
        onProbeDesktop={probeDesktop}
        onCloseSheet={() => (sheet = 'none')}
        onSetBusy={(v) => (busy = v)}
        onSync={syncWallet}
        onRefreshAll={refreshAll}
        {onToast}
        {onConfirm}
      />

      {#if marketEnabled}
      <!-- Spending Limits & Active Policy (Single Source of Truth — Market mode only) -->
      <section class="panel">
        <div class="phead">
          <h2>Spending guardrails</h2>
          {#if activePolicies.length > 0}
            <span class="ok sm-txt">● Active</span>
          {:else}
            <span class="amber sm-txt">Not armed</span>
          {/if}
        </div>

        {#if activePolicies.length === 0}
          <div class="no-policy-box sm-txt">
            No autonomous trading policy armed yet. Trades pause for manual approval until you save a policy below.
          </div>
        {/if}

        {#if s.treasury.spendGuard}
          <div class="sg-strip num">
            <div><span class="mut">Spent today</span><strong>{fmtCompactSats(s.treasury.spendGuard.spentToday)} sats</strong></div>
            <div><span class="mut">Hard daily cap</span><strong>{fmtCompactSats(s.treasury.spendGuard.maxPerDay)} sats</strong></div>
            <div><span class="mut">Max fee / tx</span><strong>{fmtCompactSats(s.treasury.spendGuard.maxFee)} sats</strong></div>
          </div>
        {/if}

        <div class="preset-seg" role="radiogroup" aria-label="Spending profile">
          <button type="button" class:on={selectedProfile === 'secure'} onclick={() => pickPreset('secure')}>
            <strong>Cautious</strong>
            <span>250 / deal · 2k / day</span>
          </button>
          <button type="button" class:on={selectedProfile === 'standard'} onclick={() => pickPreset('standard')}>
            <strong>Balanced</strong>
            <span>2k / deal · 20k / day</span>
          </button>
          <button type="button" class:on={selectedProfile === 'easy'} onclick={() => pickPreset('easy')}>
            <strong>Open</strong>
            <span>5k / deal · 50k / day</span>
          </button>
        </div>

        <div class="custom-grid">
          <label>
            <span>Role</span>
            <select bind:value={selectedRole} onchange={() => (formDirty = true)}>
              <option value="both">Buyer + Seller</option>
              <option value="seller">Seller only (0 spend)</option>
              <option value="buyer">Buyer only</option>
            </select>
          </label>
          <label>
            <span>Max per deal (sats)</span>
            <input type="number" min="1" bind:value={maxPerDeal} oninput={() => (formDirty = true)} />
          </label>
          <label>
            <span>Max per day (sats)</span>
            <input type="number" min="1" bind:value={maxPerDay} oninput={() => (formDirty = true)} />
          </label>
          <label>
            <span>0-conf max (sats)</span>
            <input type="number" min="0" bind:value={zeroConfMax} oninput={() => (formDirty = true)} />
          </label>
          <label class="full">
            <span>Allowed topics (comma-separated, blank = any)</span>
            <input type="text" bind:value={allowedTopics} oninput={() => (formDirty = true)} placeholder="devops, finance, bsv" />
          </label>
        </div>

        <div class="lim-foot">
          {#if uniquePolicies.length > 0}
            <button type="button" class="link-btn" onclick={() => (showRules = !showRules)}>
              {showRules
                ? 'Hide active rules ▾'
                : `Manage active rules (${uniquePolicies.length}${activePolicies.length > uniquePolicies.length ? ` unique · ${activePolicies.length} total` : ''}) ▸`}
            </button>
          {:else}
            <span class="sm-txt mut">Pick a preset or enter caps, then save.</span>
          {/if}
          <button type="button" class="btn-pri sm" disabled={busy} onclick={saveLimits}>
            {activePolicies.length > 0 ? 'Update policy' : 'Save policy'}
          </button>
        </div>

        {#if showRules && uniquePolicies.length > 0}
          <div class="rules-list">
            {#each uniquePolicies as g (g.key)}
              <div class="rule-card">
                <div class="rule-row">
                  <strong class="rule-role">
                    {g.roles}{#if g.ids.length > 1} <span class="mut num">×{g.ids.length}</span>{/if}
                  </strong>
                  <button type="button" class="link-btn danger" disabled={busy} onclick={() => void revokePolicyGroup(g.ids)}>
                    {g.ids.length > 1 ? `Revoke all (${g.ids.length})` : 'Revoke'}
                  </button>
                </div>
                <div class="pol-vals num">
                  <span><b>{fmtSats(g.dealCap)}</b> / deal</span>
                  <span><b>{fmtSats(g.dayCap)}</b> / day</span>
                  <span><b>{fmtSats(g.zcCap)}</b> 0-conf</span>
                  {#if g.conf}<span>AI ≥ <b>{g.conf}</b></span>{/if}
                  <span class="mut">Topics: {g.topics}</span>
                </div>
              </div>
            {/each}
          </div>
        {/if}
      </section>
      {:else if s.treasury.spendGuard}
      <section class="panel">
        <div class="phead">
          <h2>Anchor fee guard</h2>
          <span class="ok sm-txt">Fail-closed</span>
        </div>
        <div class="sg-strip num">
          <div><span class="mut">Spent today</span><strong>{fmtCompactSats(s.treasury.spendGuard.spentToday)} sats</strong></div>
          <div><span class="mut">Hard daily cap</span><strong>{fmtCompactSats(s.treasury.spendGuard.maxPerDay)} sats</strong></div>
          <div><span class="mut">Max fee / tx</span><strong>{fmtCompactSats(s.treasury.spendGuard.maxFee)} sats</strong></div>
        </div>
        <p class="mut sm-txt" style="margin:0;">
          Protects automatic 20s BSV batch anchoring. Pass <code class="mono">--enable-market</code> to arm autonomous Capsule trading policies.
        </p>
      </section>
      {/if}

      <!-- Collapsed Advanced UTXO/Baskets Disclosure -->
      {#if !isDesktopCustody}
        <div class="adv-wrap">
          <button type="button" class="link-btn" onclick={() => (showAdvanced = !showAdvanced)}>
            {showAdvanced ? 'Hide wallet internals ▾' : `Advanced · ${s.treasury.utxos} UTXOs${totalBasketItems > 0 ? ` · ${totalBasketItems} locked` : ''} ▸`}
          </button>
          {#if showAdvanced}
            <div class="adv-box">
              <div class="adv-row"><span>Confirmed</span><span class="num">{fmtSats(s.treasury.confirmedSats ?? 0)} sats</span></div>
              <div class="adv-row"><span>Pending</span><span class="num">{fmtSats(s.treasury.unprovenSats ?? 0)} sats</span></div>
              {#each baskets as b (b.basket)}
                <div class="adv-row"><span>{b.basket}</span><span class="num">{b.count} items · {fmtSats(b.totalSats)} sats</span></div>
              {/each}
            </div>
          {/if}
        </div>
      {/if}
    </div>

    <div class="right-col">
      <WalletViewActivity {actions} network={s.network} {isDesktopCustody} />
    </div>
  </div>
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 1040px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.5rem;
  }
  .head {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 1rem;
    flex-wrap: wrap;
  }
  h1 {
    margin: 0;
    font-size: var(--text-heading);
    font-weight: 700;
    letter-spacing: -0.025em;
  }
  h2 {
    margin: 0;
    font-size: 15px;
    font-weight: 600;
  }
  .sub {
    margin: 0.25rem 0 0;
    color: var(--mut);
  }
  .kill-btn {
    background: transparent;
    border: 1px solid var(--bad-line);
    color: var(--bad);
    border-radius: 8px;
    padding: 0.44rem 0.85rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .kill-btn.paused {
    background: var(--bad);
    color: #161312;
    border-color: var(--bad);
  }
  .grid {
    display: grid;
    grid-template-columns: minmax(320px, 410px) minmax(0, 1fr);
    gap: 1.25rem;
    align-items: start;
  }
  .left-col {
    display: flex;
    flex-direction: column;
    gap: 1rem;
  }
  .right-col {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    overflow: hidden;
  }
  .panel {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    padding: 1.15rem 1.2rem;
    display: flex;
    flex-direction: column;
    gap: 0.85rem;
  }
  .balance-panel {
    align-items: center;
    text-align: center;
  }
  .net-tag {
    font-size: 12px;
    font-weight: 600;
    color: var(--mut);
  }
  .net-tag.ok { color: var(--ok); }
  .net-tag.amber { color: var(--amber); }
  .bal {
    font-size: 2.8rem;
    font-weight: 700;
    letter-spacing: -0.04em;
    line-height: 1;
  }
  .unit {
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .spark {
    width: 100%;
    max-width: 280px;
    height: 36px;
  }
  .desktop-btn {
    display: inline-flex;
    align-items: center;
    gap: 0.38rem;
  }
  .dt-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--ok);
    display: inline-block;
  }
  .dt-dot.warn {
    background: var(--amber, #f59e0b);
  }
  .act-bar {
    display: flex;
    justify-content: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .phead {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
  }
  .preset-seg {
    display: grid;
    grid-template-columns: repeat(3, 1fr);
    gap: 0.45rem;
  }
  .preset-seg button {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    padding: 0.55rem 0.5rem;
    color: var(--mut);
    cursor: pointer;
    display: flex;
    flex-direction: column;
    align-items: center;
    gap: 2px;
    font-size: 12px;
  }
  .preset-seg button strong {
    color: var(--ink2);
    font-size: var(--text-sm);
  }
  .preset-seg button.on {
    border-color: var(--amber);
    background: var(--amber-soft);
  }
  .preset-seg button.on strong { color: var(--ink); }
  .lim-foot {
    display: flex;
    align-items: center;
    justify-content: space-between;
  }
  .custom-grid {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.6rem;
    padding-top: 0.5rem;
    border-top: 1px solid var(--line);
  }
  .custom-grid label {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    font-size: 12px;
    color: var(--mut);
  }
  .custom-grid label.full { grid-column: 1 / -1; }
  .custom-grid input {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.6rem;
    font-size: var(--text-sm);
  }
  .custom-grid select {
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.42rem 0.6rem;
    font-size: var(--text-sm);
  }
  .rules-list {
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
  }
  .rule-card {
    padding: 0.6rem 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 9px;
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
  }
  .rule-role {
    font-size: var(--text-sm);
    color: var(--ink);
    text-transform: capitalize;
  }
  .pol-vals {
    display: flex;
    flex-wrap: wrap;
    gap: 0.45rem 0.85rem;
    font-size: 12.5px;
    color: var(--ink2);
  }
  .pol-vals b { color: var(--amber); font-weight: 600; }
  .no-policy-box {
    padding: 0.55rem 0.75rem;
    background: rgba(245, 158, 11, 0.08);
    border: 1px solid rgba(245, 158, 11, 0.28);
    border-radius: 9px;
    color: var(--ink2);
  }
  .sg-strip {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.5rem;
    padding: 0.55rem 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 9px;
    font-size: 12px;
  }
  .sg-strip > div { display: flex; flex-direction: column; gap: 0.12rem; }
  .sg-strip strong { font-size: 13px; color: var(--ink); }
  .rule-row {
    display: flex;
    justify-content: space-between;
    align-items: center;
    color: var(--ink2);
  }
  .adv-wrap {
    padding: 0 0.25rem;
  }
  .adv-box {
    margin-top: 0.55rem;
    padding: 0.75rem 0.9rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 9px;
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    font-size: 12.5px;
    color: var(--mut);
  }
  .adv-row {
    display: flex;
    justify-content: space-between;
  }
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: 8px;
    font-weight: 600;
    cursor: pointer;
  }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    font-weight: 500;
    cursor: pointer;
  }
  .btn-sec.on,
  .btn-sec:hover:not(:disabled) {
    border-color: var(--amber);
    color: var(--ink);
  }
  .sm { padding: 0.38rem 0.78rem; font-size: var(--text-sm); }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12.5px;
    cursor: pointer;
  }
  .link-btn:hover { color: var(--ink); }
  .link-btn.danger:hover { color: var(--bad); }
  .sm-txt { font-size: 12.5px; }
  .mut { color: var(--mut); }
  .ok { color: var(--ok); }
  .amber { color: var(--amber); }
  .deposit-box {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    padding: 0.58rem 0.75rem;
    background: var(--bg);
    border: 1px solid var(--line2);
    border-radius: 9px;
  }
  .dep-lbl { font-size: 11.5px; color: var(--mut); }
  .dep-row { display: flex; align-items: center; gap: 0.5rem; min-width: 0; }
  .dep-row code {
    flex: 1;
    min-width: 0;
    font-size: 12.5px;
    color: var(--amber);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .dep-copy {
    flex-shrink: 0;
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    color: var(--ink2);
    font: inherit;
    font-size: 12px;
    padding: 0.2rem 0.55rem;
    cursor: pointer;
  }
  .dep-copy:hover { border-color: var(--amber); color: var(--ink); }
  .pending-box {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    padding: 0.6rem 0.75rem;
    background: rgba(245, 158, 11, 0.08);
    border: 1px solid rgba(245, 158, 11, 0.3);
    border-radius: 9px;
  }
  .pending-item { display: flex; flex-wrap: wrap; align-items: center; gap: 0.45rem; font-size: 12.5px; }

  @media (max-width: 860px) {
    .grid { grid-template-columns: 1fr; }
    .page { padding: 1rem 1rem 2rem; }
  }
</style>
