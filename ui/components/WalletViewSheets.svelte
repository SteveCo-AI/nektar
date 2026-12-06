<script lang="ts" module>
  export interface PendingExternalDeposit {
    txid: string
    vout: number
    sats: number
    height: number
    reason: string
  }
  export interface DesktopProbeState {
    available: boolean
    wireUrl: string
    transport?: string
    network?: string
    identityPub?: string
    error?: string
  }
</script>

<script lang="ts">
  import type { State } from '../lib/types'
  import { operatorFetch, switchNetworkProfile } from '../lib/api'
  import { fmtSats, shortHash } from '../lib/format'

  interface Props {
    s: State
    sheet: 'none' | 'receive' | 'send' | 'desktop'
    busy: boolean
    desktopProbe: DesktopProbeState | null
    desktopChecking: boolean
    onSelectSheet: (next: 'none' | 'receive' | 'send' | 'desktop') => void
    onProbeDesktop: () => Promise<void>
    onCloseSheet: () => void
    onSetBusy: (v: boolean) => void
    onSync: (silent?: boolean) => Promise<void>
    onRefreshAll: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
  }

  let {
    s,
    sheet,
    busy,
    desktopProbe,
    desktopChecking,
    onSelectSheet,
    onProbeDesktop,
    onCloseSheet,
    onSetBusy,
    onSync,
    onRefreshAll,
    onToast,
    onConfirm
  }: Props = $props()

  let sendTo = $state('')
  let sendSats = $state('')
  let desktopSats = $state('10000')
  let copiedAddr = $state(false)
  let copiedCustodyCmd = $state(false)
  let qrMode = $state<'uri' | 'raw'>('uri')
  let qrSvg = $state('')
  let qrPayload = $state('')
  let importInput = $state('')
  let importing = $state(false)

  const desktopNetworkMismatch = $derived.by(() => {
    if (!desktopProbe?.available || !desktopProbe.network) return false
    const dtNet = desktopProbe.network.toLowerCase()
    const myNet = s.network.toLowerCase()
    const dtIsMain = dtNet === 'main' || dtNet === 'mainnet'
    const myIsMain = myNet === 'main' || myNet === 'mainnet'
    return dtIsMain !== myIsMain
  })

  const directCustodyCmd = $derived(
    s.network === 'main'
      ? 'nektar up --mainnet --confirm I_UNDERSTAND --wallet client'
      : 'nektar up --wallet client'
  )

  async function copyCustodyCmd() {
    await navigator.clipboard.writeText(directCustodyCmd).catch(() => {})
    copiedCustodyCmd = true
    onToast('Command copied')
    setTimeout(() => (copiedCustodyCmd = false), 1500)
  }

  async function loadQR(mode: 'uri' | 'raw') {
    try {
      const r = await fetch(`/v1/wallet/qr?mode=${mode}&format=json`)
      if (r.ok) {
        const j = (await r.json()) as { svg?: string; payload?: string }
        qrSvg = j.svg ?? ''
        qrPayload = j.payload ?? ''
      }
    } catch {}
  }

  $effect(() => {
    if (sheet === 'receive') {
      void loadQR(qrMode)
    }
  })

  // Auto-check for incoming deposits every 5s while the Receive sheet is open.
  $effect(() => {
    if (sheet !== 'receive') return
    const timer = setInterval(() => {
      if (!busy && !importing) void onSync(true)
    }, 5000)
    return () => clearInterval(timer)
  })

  async function importTxOrBeef() {
    const raw = importInput.trim()
    if (!raw) return
    importing = true
    try {
      const isTxID = /^[0-9a-fA-F]{64}$/.test(raw)
      const payload = isTxID ? { txid: raw.toLowerCase() } : { beefHex: raw }
      const r = await fetch('/v1/wallet/import', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'X-Nektar-CSRF': '1' },
        body: JSON.stringify(payload)
      })
      const j = (await r.json().catch(() => ({}))) as { import?: { sats?: number; outputs?: number }; error?: string }
      if (!r.ok) {
        onToast(j.error ?? `Import failed (${r.status})`, true)
        return
      }
      importInput = ''
      const sats = j.import?.sats ?? 0
      onToast(sats > 0 ? `+${fmtSats(sats)} sats internalized ✓` : 'Transaction imported ✓')
      await onRefreshAll()
    } finally {
      importing = false
    }
  }

  async function copyAddr() {
    if (!s.treasury.address) return
    await navigator.clipboard.writeText(s.treasury.address).catch(() => {})
    copiedAddr = true
    setTimeout(() => (copiedAddr = false), 1500)
  }

  async function fundDesktop() {
    const amt = Math.floor(Number(desktopSats) || 0)
    if (amt < 100) return onToast('Enter at least 100 sats', true)
    onSetBusy(true)
    try {
      const r = await operatorFetch('POST', '/v1/wallet/fund-desktop', { sats: amt }, 'Fund from BSV Desktop')
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { satoshis?: number; error?: string }
      if (!r.ok) onToast(j.error ?? `Desktop fund failed (${r.status})`, true)
      else {
        onCloseSheet()
        onToast(`+${fmtSats(j.satoshis ?? amt)} sats funded ✓`)
        await onRefreshAll()
      }
    } finally {
      onSetBusy(false)
    }
  }

  async function sendFunds() {
    const dest = sendTo.trim()
    const amt = Math.floor(Number(sendSats) || 0)
    if (!dest || amt <= 0) return onToast('Enter destination and amount', true)
    const payload: Record<string, unknown> = { to: dest, sats: amt }
    if (s.network === 'main') {
      const ok = await onConfirm('Confirm Mainnet Send', `Send ${fmtSats(amt)} real sats to ${shortHash(dest, 10, 6)}?`)
      if (!ok) return
      payload.confirm = 'I_UNDERSTAND'
    }
    onSetBusy(true)
    try {
      const r = await operatorFetch('POST', '/v1/wallet/send', payload, 'Authorize outgoing payment')
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok) onToast(j.error ?? `Send failed (${r.status})`, true)
      else {
        sendSats = ''
        onCloseSheet()
        onToast(`Sent ${fmtSats(amt)} sats ✓`)
        await onRefreshAll()
      }
    } finally {
      onSetBusy(false)
    }
  }

  let switchingNet = $state(false)

  async function switchToDesktopNetwork() {
    if (!desktopProbe?.network) return
    const dtIsMain = desktopProbe.network.toLowerCase() === 'main' || desktopProbe.network.toLowerCase() === 'mainnet'
    const target: 'main' | 'test' = dtIsMain ? 'main' : 'test'
    if (dtIsMain) {
      const ok = await onConfirm(
        'Switch to BSV Mainnet',
        'Start Nektar on BSV Mainnet (:18420) so it matches BSV Desktop? Seller-only zero-risk policy is armed by default until you fund it.'
      )
      if (!ok) return
    }
    switchingNet = true
    try {
      const res = await switchNetworkProfile(target, dtIsMain ? 'I_UNDERSTAND' : undefined)
      if (!res || !res.ok) {
        onToast(res?.data?.error ?? 'Network switch failed', true)
        return
      }
      if (res.data.daemonLive && res.data.url) {
        onToast(`Opening Nektar ${res.data.network.toUpperCase()}…`)
        window.location.href = res.data.url
        return
      }
      onToast(`Switched active profile to ${res.data.network.toUpperCase()} (:${res.data.port})`)
    } finally {
      switchingNet = false
    }
  }

  async function sweepAll(toDesktop: boolean) {
    const dest = sendTo.trim()
    if (!toDesktop && !dest) return onToast('Enter destination address', true)
    const ok = await onConfirm(
      'Sweep Wallet',
      `Move all ${fmtSats(s.treasury.sats)} sats to ${toDesktop ? 'BSV Desktop' : shortHash(dest, 10, 6)}?`
    )
    if (!ok) return
    const payload: Record<string, unknown> = toDesktop ? { toDesktop: true } : { to: dest }
    if (s.network === 'main') payload.confirm = 'I_UNDERSTAND'
    onSetBusy(true)
    try {
      const r = await operatorFetch('POST', '/v1/wallet/sweep', payload, 'Authorize full wallet sweep')
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as {
        sweptSats?: number
        partialRecoveryPending?: boolean
        partialRecoveryNote?: string
        error?: string
      }
      if (!r.ok) {
        onToast(j.partialRecoveryNote ?? j.error ?? `Sweep failed (${r.status})`, true)
      } else {
        onCloseSheet()
        onToast(j.partialRecoveryPending && j.partialRecoveryNote ? j.partialRecoveryNote : `Swept ${fmtSats(j.sweptSats ?? 0)} sats ✓`)
        await onRefreshAll()
      }
    } finally {
      onSetBusy(false)
    }
  }
</script>

{#if sheet === 'receive'}
  <section class="sheet receive-sheet">
    <div class="qr-head">
      <div>
        <div class="slbl">Deposit Address ({s.network === 'main' ? 'BSV Mainnet · real sats' : s.network})</div>
        {#if s.network === 'main'}
          <div class="qr-tip">Recommended starter float: <b>5,000–10,000 sats</b> (~$0.003)</div>
        {/if}
      </div>
      <div class="qr-tabs">
        <button class="mini" class:on={qrMode === 'uri'} onclick={() => (qrMode = 'uri')}>bitcoin: URI</button>
        <button class="mini" class:on={qrMode === 'raw'} onclick={() => (qrMode = 'raw')}>Raw Address</button>
      </div>
    </div>

    {#if qrSvg}
      <div class="qr-wrap">
        <div class="qr-box">{@html qrSvg}</div>
      </div>
    {/if}

    <div class="addr-row">
      <code class="mono">{qrPayload || s.treasury.address || 'Initializing…'}</code>
      <button class="mini" onclick={copyAddr}>{copiedAddr ? 'Copied ✓' : 'Copy'}</button>
      <button class="mini" onclick={() => void onSync(false)} disabled={busy}>{busy ? 'Checking…' : 'Check Now'}</button>
    </div>

    <div class="listen-note-row">
      <span class="listen-note">Auto-checking for incoming deposits every 5s while this panel is open…</span>
      <button type="button" class="txt-btn" onclick={() => onSelectSheet('desktop')}>
        Or connect BSV Desktop →
      </button>
    </div>

    <form
      class="import-row"
      onsubmit={(e) => {
        e.preventDefault()
        void importTxOrBeef()
      }}
    >
      <input
        class="in"
        bind:value={importInput}
        placeholder="Already sent? Paste 64-char TxID or BEEF hex to import immediately"
      />
      <button type="submit" class="mini" disabled={importing || !importInput.trim()}>
        {importing ? 'Importing…' : 'Import'}
      </button>
    </form>
  </section>
{:else if sheet === 'desktop'}
  <section class="sheet">
    <div class="qr-head">
      <div>
        <div class="slbl">BSV Desktop Wallet (:3321)</div>
        <div class="qr-tip">
          {#if desktopChecking && !desktopProbe}
            Checking local BSV Desktop on 127.0.0.1:3321…
          {:else if desktopProbe?.available && !desktopNetworkMismatch}
            <span class="dt-ok">● Connected on {desktopProbe.wireUrl} ({desktopProbe.network || s.network})</span>
          {:else if desktopProbe?.available && desktopNetworkMismatch}
            <span class="dt-warn">● Network mismatch: BSV Desktop is on {desktopProbe.network}, Nektar is on {s.network}</span>
          {:else if desktopProbe?.error}
            <span class="dt-off">○ BSV Desktop on {desktopProbe.wireUrl || '127.0.0.1:3321'}: {desktopProbe.error}</span>
          {:else}
            <span class="dt-off">○ Not detected on 127.0.0.1:3321 — open BSV Desktop / Metanet Desktop, then click Recheck</span>
          {/if}
        </div>
      </div>
      <button type="button" class="mini" onclick={() => void onProbeDesktop()} disabled={desktopChecking}>
        {desktopChecking ? 'Checking…' : 'Recheck'}
      </button>
    </div>

    {#if desktopProbe?.available && desktopNetworkMismatch}
      <div class="dt-mismatch-cta">
        <button type="button" class="pri-btn" onclick={() => void switchToDesktopNetwork()} disabled={switchingNet || busy}>
          {switchingNet
            ? 'Switching…'
            : desktopProbe.network?.toLowerCase().startsWith('main')
              ? 'Switch Nektar to Mainnet & Connect'
              : 'Switch Nektar to Testnet & Connect'}
        </button>
      </div>
    {/if}

    <div class="dt-opt">
      <div class="dt-opt-lbl">Option 1 — Top up Nektar wallet (recommended · 1 click, 1 popup)</div>
      <div class="dt-presets">
        {#each ['1000', '5000', '10000', '25000'] as preset (preset)}
          <button
            type="button"
            class="mini"
            class:on={desktopSats === preset}
            onclick={() => (desktopSats = preset)}
            disabled={busy}
          >
            {fmtSats(Number(preset))}
          </button>
        {/each}
      </div>
      <div class="srow">
        <input class="in" type="number" min="100" bind:value={desktopSats} placeholder="Satoshis" />
        <button
          class="pri-btn"
          onclick={fundDesktop}
          disabled={busy || !desktopProbe?.available || desktopNetworkMismatch}
        >
          Transfer
        </button>
      </div>
    </div>

    <div class="dt-opt dt-opt-sep">
      <div class="dt-opt-lbl">Advanced — External signer custody (zero local keys in Nektar)</div>
      <div class="addr-row">
        <code class="mono">{directCustodyCmd}</code>
        <button type="button" class="mini" onclick={copyCustodyCmd}>
          {copiedCustodyCmd ? 'Copied ✓' : 'Copy'}
        </button>
      </div>
    </div>
  </section>
{:else if sheet === 'send'}
  <section class="sheet">
    <div class="slbl">Send Satoshis</div>
    <input class="in" bind:value={sendTo} placeholder="BSV address or identity key" />
    <div class="srow">
      <input class="in" type="number" min="1" bind:value={sendSats} placeholder="Amount (sats)" />
      <button class="pri-btn" onclick={sendFunds} disabled={busy}>Send</button>
    </div>
    <div class="sweep-links">
      <button class="txt-btn" onclick={() => sweepAll(false)} disabled={busy}>Sweep all to address</button>
      <span>·</span>
      <button class="txt-btn" onclick={() => sweepAll(true)} disabled={busy}>Sweep to BSV Desktop</button>
    </div>
  </section>
{/if}

<style>
  .sheet {
    padding: 1rem 1.15rem;
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    background: var(--surf);
    display: grid;
    gap: 0.7rem;
  }
  .receive-sheet { display: grid; gap: 0.7rem; }
  .qr-head { display: flex; align-items: flex-start; justify-content: space-between; gap: 0.6rem; flex-wrap: wrap; }
  .qr-tip { font-size: 12.5px; color: var(--mut); margin-top: 0.15rem; }
  .qr-tip b { color: var(--ink); }
  .qr-tabs { display: inline-flex; gap: 2px; background: var(--bg); border: 1px solid var(--line); border-radius: 8px; padding: 2px; }
  .mini {
    flex-shrink: 0;
    background: transparent;
    color: var(--mut);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 0.28rem 0.68rem;
    font: inherit;
    font-size: 12.5px;
    font-weight: 500;
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .qr-tabs .mini { border: 0; border-radius: 6px; }
  .mini:hover { color: var(--ink); border-color: var(--line2); }
  .mini.on { background: var(--surf2); color: var(--ink); font-weight: 600; border-color: var(--amber); }
  .qr-wrap { display: flex; justify-content: center; padding: 0.25rem 0; }
  .qr-box {
    width: 196px; height: 196px; background: #ffffff; padding: 8px;
    border-radius: 10px; border: 1px solid var(--line2);
  }
  .qr-box :global(svg) { width: 100%; height: 100%; display: block; }
  .slbl { font-size: var(--text-sm); font-weight: 600; color: var(--ink); }
  .addr-row {
    display: flex; align-items: center; gap: 0.5rem; min-width: 0;
    background: var(--bg); border: 1px solid var(--line); border-radius: 8px; padding: 0.5rem 0.75rem;
  }
  .addr-row code { flex: 1; min-width: 0; font-size: 12.5px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .srow { display: flex; gap: 0.5rem; }
  .in {
    flex: 1; min-width: 120px; background: var(--bg); border: 1px solid var(--line2); border-radius: 8px;
    color: var(--ink); padding: 0.48rem 0.72rem; font: inherit; font-size: var(--text-sm); outline: none;
  }
  .in:focus { border-color: var(--amber); }
  .pri-btn {
    background: var(--amber); color: #161312; border: 0; border-radius: 8px;
    padding: 0.48rem 1rem; font: inherit; font-size: var(--text-sm); font-weight: 600; cursor: pointer;
  }
  .pri-btn:disabled { opacity: 0.45; cursor: default; }
  .sweep-links { display: flex; gap: 0.5rem; align-items: center; font-size: 12.5px; color: var(--mut2); }
  .txt-btn { background: none; border: 0; color: var(--mut); font: inherit; font-size: 12.5px; cursor: pointer; padding: 0; }
  .txt-btn:hover { color: var(--amber); }
  .listen-note-row { display: flex; align-items: center; justify-content: space-between; gap: 0.6rem; flex-wrap: wrap; }
  .listen-note { font-size: 12px; color: var(--ok); }
  .dt-ok { color: var(--ok); font-weight: 500; }
  .dt-warn { color: var(--amber); font-weight: 500; }
  .dt-off { color: var(--mut); }
  .dt-opt { display: grid; gap: 0.4rem; }
  .dt-presets { display: flex; gap: 0.35rem; flex-wrap: wrap; }
  .dt-mismatch-cta { display: flex; justify-content: flex-start; }
  .dt-opt-sep { padding-top: 0.6rem; border-top: 1px solid var(--line); }
  .dt-opt-lbl { font-size: 12px; color: var(--mut); font-weight: 500; }
  .import-row { display: flex; gap: 0.5rem; align-items: center; padding-top: 0.45rem; border-top: 1px solid var(--line); }
</style>
