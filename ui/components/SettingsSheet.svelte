<script lang="ts">
  import { onMount } from 'svelte'
  import { slide } from 'svelte/transition'
  import type {
    HubCatalogEntry,
    PiiScrubMode,
    PolicySortPreference,
    PulseSignal,
    State
  } from '../lib/types'
  import { generateCedarDsl, type CedarPolicyConfig } from '../lib/cedar'
  import { operatorFetch, postJSON, switchNetworkProfile } from '../lib/api'
  import { agoUnix, fmtBytes, prettyMemoryName, shortHash, shortHost } from '../lib/format'
  import { accordionSlide } from '../lib/motion'
  import type { ResolvedTheme, ThemePreference } from '../lib/theme'
  import { clearanceTierForLevel } from '../lib/trust'
  import {
    JURISDICTION_PACKS,
    computeCombinedPolicyHash,
    detectPolicyConflicts,
    type JurisdictionId
  } from '../lib/governance'

  interface Props {
    s: State
    live: boolean
    pulse: PulseSignal | null
    marketEnabled: boolean
    themePref: ThemePreference
    resolvedTheme: ResolvedTheme
    onChangeTheme: (next: ThemePreference) => void
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
    onConfirm: (title: string, detail: string) => Promise<boolean>
    onOpenMetrics?: () => void
    onOpenWallet?: () => void
  }

  let { s, live, pulse, marketEnabled, themePref, resolvedTheme, onChangeTheme, onRefresh, onToast, onConfirm, onOpenMetrics, onOpenWallet }: Props = $props()

  let switchBusy = $state(false)
  let switchMsg = $state('')
  let backingUp = $state(false)
  let hubs = $state<HubCatalogEntry[]>([])
  let addHubUrl = $state('')
  let hubBusy = $state('')
  let embedModel = $state('')
  let embedPct = $state(0)
  let embedActive = $state(false)
  let showDev = $state(false)
  let showRaw = $state(false)

  // AWS Cedar Policy visual editor draft state
  let roleBuyer = $state(true)
  let roleSeller = $state(true)
  let maxPerDeal = $state('250')
  let maxPerDay = $state('20000')
  let zeroConfMax = $state('1000')
  let domainsText = $state('postgres, sre, compliance')
  let sortPreference = $state<PolicySortPreference>('policy_fit')
  let piiScrubMode = $state<PiiScrubMode>('redact')
  let requireAnchored = $state(true)
  let killSwitch = $state(false)
  let policyBusy = $state(false)
  let zkBusy = $state(false)
  let keyBusy = $state(false)
  let govBusy = $state(false)
  let lastSyncedPolicyHash = $state('')
  let lastSyncedGovKey = $state('')

  // Phase 4: Governance (Cedar ∧ PolicyDAG), Key Horizon & Quorum, ZK/Determinism
  let activeJurisdictions = $state<JurisdictionId[]>(['global', 'eu_gdpr'])
  let deprecationHorizonDays = $state<number>(30)
  let quorumRequired = $state<number>(2)
  let quorumTotal = $state<number>(3)
  let privateZkDefault = $state<boolean>(false)
  let deterministicRetrieval = $state<boolean>(true)
  let strictGroundedProxy = $state<boolean>(true)

  const activePolicy = $derived(s.marketBook?.activePolicy)
  const brc100 = $derived(s.treasury.brc100)
  const zk = $derived(s.zk)
  const governance = $derived(s.governance ?? null)
  const keyLifecycle = $derived(s.keyLifecycle ?? null)
  const accessAudit = $derived(s.accessAudit ?? [])
  const isMain = $derived(s.network === 'main' || s.network === 'mainnet')
  const zkEnabled = $derived(Boolean(zk?.enabled))
  const zkStrictChecked = $derived(isMain || Boolean(zk?.requireAuditedProductionZk))

  $effect(() => {
    const g = governance
    if (!g) return
    const k = `${(g.activeJurisdictions ?? []).join(',')}:${g.deprecationHorizonDays}:${g.quorumRequired}/${g.quorumTotal}:${g.privateZkDefault}:${g.deterministicRetrieval}:${g.strictGroundedProxy}`
    if (k !== lastSyncedGovKey) {
      lastSyncedGovKey = k
      activeJurisdictions = (g.activeJurisdictions?.length ? [...g.activeJurisdictions] : ['global']) as JurisdictionId[]
      deprecationHorizonDays = g.deprecationHorizonDays ?? 30
      quorumRequired = g.quorumRequired ?? 2
      quorumTotal = g.quorumTotal ?? 3
      privateZkDefault = Boolean(g.privateZkDefault)
      deterministicRetrieval = g.deterministicRetrieval !== false
      strictGroundedProxy = g.strictGroundedProxy !== false
    }
  })

  $effect(() => {
    const ap = activePolicy
    const apRoles = ap?.roles ?? []
    const apDomains = ap?.domains ?? []
    const key = ap
      ? `${ap.policyHash || ap.policyId}:${ap.maxPerDeal}:${ap.maxPerDay}:${ap.zeroConfMax}:${ap.sortPreference}:${ap.piiScrubMode}:${ap.requireAnchored}:${ap.killSwitch}:${apRoles.join(',')}:${apDomains.join(',')}`
      : ''
    if (ap && key !== lastSyncedPolicyHash) {
      lastSyncedPolicyHash = key
      roleBuyer = apRoles.includes('buyer')
      roleSeller = apRoles.includes('seller')
      maxPerDeal = String(ap.maxPerDeal)
      maxPerDay = String(ap.maxPerDay)
      zeroConfMax = String(ap.zeroConfMax ?? 1000)
      domainsText = apDomains.join(', ')
      sortPreference = ap.sortPreference ?? 'policy_fit'
      piiScrubMode = ap.piiScrubMode ?? 'redact'
      requireAnchored = ap.requireAnchored !== false
      killSwitch = Boolean(ap.killSwitch || s.autonomy?.killSwitch)
    }
  })

  const draftRoles = $derived(
    [roleBuyer ? 'buyer' : '', roleSeller ? 'seller' : ''].filter(Boolean)
  )
  const draftDomains = $derived(
    domainsText
      .split(',')
      .map((d) => d.trim().toLowerCase())
      .filter(Boolean)
  )
  const draftCedarConfig = $derived<CedarPolicyConfig>({
    policyId: activePolicy?.policyId ?? 'pol-default-both',
    policyHash: activePolicy?.policyHash,
    roles: draftRoles,
    domains: draftDomains,
    maxPerDeal: Math.max(1, parseInt(maxPerDeal, 10) || 1),
    maxPerDay: Math.max(1, parseInt(maxPerDay, 10) || 1),
    zeroConfMax: Math.max(0, parseInt(zeroConfMax, 10) || 0),
    sortPreference,
    piiScrubMode,
    requireAnchored,
    killSwitch
  })
  const liveCedarDsl = $derived(generateCedarDsl(draftCedarConfig))
  const policyConflicts = $derived(
    detectPolicyConflicts(draftCedarConfig, {
      activeJurisdictions,
      deprecationHorizonDays,
      quorumRequired,
      quorumTotal
    })
  )
  const liveCombinedPolicyHash = $derived(
    computeCombinedPolicyHash(
      activePolicy?.policyHash || 'cedar-default',
      activeJurisdictions,
      deprecationHorizonDays,
      quorumRequired
    )
  )
  const policyDirty = $derived(
    !activePolicy ||
      activePolicy.maxPerDeal !== draftCedarConfig.maxPerDeal ||
      activePolicy.maxPerDay !== draftCedarConfig.maxPerDay ||
      (activePolicy.zeroConfMax ?? 1000) !== draftCedarConfig.zeroConfMax ||
      activePolicy.sortPreference !== draftCedarConfig.sortPreference ||
      activePolicy.piiScrubMode !== draftCedarConfig.piiScrubMode ||
      activePolicy.requireAnchored !== draftCedarConfig.requireAnchored ||
      activePolicy.killSwitch !== draftCedarConfig.killSwitch ||
      (activePolicy.roles ?? []).join(',') !== draftCedarConfig.roles.join(',') ||
      (activePolicy.domains ?? []).join(',') !== draftCedarConfig.domains.join(',')
  )

  async function saveGovernancePatch(patch: Record<string, unknown>, okMsg: string) {
    if (govBusy) return
    govBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; error?: string }>('/v1/governance', patch)
      if (!r.ok || r.data.error) {
        onToast(r.data.error ?? 'Could not update governance settings', true)
        return
      }
      onToast(okMsg)
      await onRefresh()
    } finally {
      govBusy = false
    }
  }

  function toggleJurisdiction(id: JurisdictionId) {
    const exists = activeJurisdictions.includes(id)
    let next: JurisdictionId[]
    if (exists) {
      next = activeJurisdictions.filter((x) => x !== id)
      if (next.length === 0) next = ['global']
    } else {
      next = [...activeJurisdictions, id]
    }
    activeJurisdictions = next
    void saveGovernancePatch(
      { activeJurisdictions: next },
      `Active jurisdictions updated (${next.length} pack${next.length === 1 ? '' : 's'})`
    )
  }

  function setDeprecationHorizon(days: number) {
    deprecationHorizonDays = days
    void saveGovernancePatch({ deprecationHorizonDays: days }, `Key deprecation horizon set to ${days}d`)
  }

  function setQuorumThreshold(req: number, tot: number) {
    quorumRequired = req
    quorumTotal = tot
    void saveGovernancePatch({ quorumRequired: req, quorumTotal: tot }, `Quorum threshold set to ${req}-of-${tot} MuSig2`)
  }

  function autoResolvePolicyConflicts() {
    if (activeJurisdictions.includes('eu_gdpr') || activeJurisdictions.includes('ch_finma')) {
      piiScrubMode = 'block'
    }
    if (activeJurisdictions.includes('ch_finma')) {
      requireAnchored = true
      if ((parseInt(zeroConfMax, 10) || 0) > 500) zeroConfMax = '500'
    }
    if (activeJurisdictions.includes('us_soc2')) {
      requireAnchored = true
    }
    onToast('Adjusted Cedar draft to satisfy active PolicyDAG rules — click Save & commit')
  }

  async function saveCedarPolicy(e?: Event) {
    e?.preventDefault()
    if (policyBusy) return
    const body: Record<string, unknown> = {
      roles: draftCedarConfig.roles,
      domains: draftCedarConfig.domains,
      maxPerDeal: draftCedarConfig.maxPerDeal,
      maxPerDay: draftCedarConfig.maxPerDay,
      zeroConfMax: draftCedarConfig.zeroConfMax,
      sortPreference: draftCedarConfig.sortPreference,
      piiScrubMode: draftCedarConfig.piiScrubMode,
      requireAnchored: draftCedarConfig.requireAnchored,
      killSwitch: draftCedarConfig.killSwitch
    }
    if (isMain) {
      const ok = await onConfirm(
        'Commit Mainnet Cedar policy',
        `Update Mainnet limits to ${draftCedarConfig.maxPerDeal} sats/deal and ${draftCedarConfig.maxPerDay} sats/day?`
      )
      if (!ok) return
    }
    policyBusy = true
    try {
      const r = await operatorFetch('POST', '/v1/policies', body, 'Commit AWS Cedar policy')
      if (r && r.ok) {
        onToast('AWS Cedar policy saved & committed')
        await onRefresh()
      } else if (r) {
        const j = (await r.json().catch(() => ({}))) as { error?: string }
        onToast(j.error ?? 'Could not save Cedar policy', true)
      }
    } finally {
      policyBusy = false
    }
  }

  async function copyCedarDsl() {
    await navigator.clipboard.writeText(liveCedarDsl).catch(() => {})
    onToast('Cedar DSL copied')
  }

  async function toggleZkEnabled(next: boolean) {
    if (zkBusy) return
    zkBusy = true
    try {
      const r = await operatorFetch(
        'POST',
        '/v1/zk/policy',
        { experimentalZkEnabled: next },
        next ? 'Enable experimental ZK' : 'Disable experimental ZK'
      )
      if (r && r.ok) {
        onToast(
          next
            ? isMain
              ? 'Experimental ZK enabled (Mainnet audit gate remains enforced)'
              : 'Experimental ZK enabled (Gear 1 PLONK & Gear 2 Groth16)'
            : 'Experimental ZK disabled · using standard BSV Merkle SPV'
        )
        await onRefresh()
      } else {
        onToast('Could not update experimental ZK setting', true)
      }
    } finally {
      zkBusy = false
    }
  }

  async function toggleZkStrict(next: boolean) {
    if (isMain || zkBusy) return
    zkBusy = true
    try {
      const r = await operatorFetch(
        'POST',
        '/v1/zk/policy',
        { requireAuditedProductionZk: next },
        'Update ZK audit policy'
      )
      if (r && r.ok) {
        onToast(
          next
            ? 'Strict ZK gate enabled · unaudited dev proofs blocked'
            : 'Testnet dev ZK proofs allowed (Mainnet remains blocked)'
        )
        await onRefresh()
      } else {
        onToast('Could not update ZK policy', true)
      }
    } finally {
      zkBusy = false
    }
  }

  async function rotateSigningKey() {
    if (keyBusy) return
    keyBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; keyLifecycle?: { activeEpoch: number }; error?: string }>(
        '/v1/security/keys/rotate',
        { reason: 'Scheduled operator rotation' }
      )
      if (!r.ok || r.data.error) {
        onToast(r.data.error ?? 'Could not rotate signing key', true)
        return
      }
      const nextEpoch = r.data.keyLifecycle?.activeEpoch ?? (keyLifecycle?.activeEpoch ?? 0) + 1
      onToast(`Rotated to Epoch #${nextEpoch} · prior proofs remain valid`)
      await onRefresh()
    } finally {
      keyBusy = false
    }
  }

  async function revokeSigningKey() {
    if (keyBusy || !keyLifecycle) return
    const curEpoch = keyLifecycle.activeEpoch
    const ok = await onConfirm(
      `Revoke signing key Epoch #${curEpoch}?`,
      `Receipts signed under Epoch #${curEpoch} will fail verification immediately, and a fresh replacement Epoch #${curEpoch + 1} will be issued.`
    )
    if (!ok) return
    keyBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; keyLifecycle?: { activeEpoch: number }; error?: string }>(
        '/v1/security/keys/revoke',
        { epoch: curEpoch, reason: 'Operator emergency revocation' }
      )
      if (!r.ok || r.data.error) {
        onToast(r.data.error ?? 'Could not revoke signing key', true)
        return
      }
      const nextEpoch = r.data.keyLifecycle?.activeEpoch ?? curEpoch + 1
      onToast(`Revoked Epoch #${curEpoch} · issued replacement Epoch #${nextEpoch}`)
      await onRefresh()
    } finally {
      keyBusy = false
    }
  }

  async function loadExtras() {
    try {
      const er = await fetch('/v1/embeddings/status')
      if (er.ok) {
        const j = (await er.json()) as { active?: boolean; model?: string; coveragePct?: number }
        embedActive = Boolean(j.active)
        embedModel = j.model || ''
        embedPct = j.coveragePct ?? 0
      }
    } catch {}
    if (marketEnabled) {
      try {
        const hr = await fetch('/v1/hubs')
        if (hr.ok) {
          const j = (await hr.json()) as { hubs?: HubCatalogEntry[] }
          hubs = j.hubs ?? []
        }
      } catch {}
    }
  }

  onMount(() => {
    void loadExtras()
  })

  let lastSeq = 0
  $effect(() => {
    if (!pulse || pulse.seq === lastSeq) return
    lastSeq = pulse.seq
    if (pulse.event === 'host_joined' || pulse.event === 'host_left' || pulse.event === 'hub_joined' || pulse.event === 'hub_left') {
      void loadExtras()
    }
  })

  async function switchNet(target: 'main' | 'test') {
    switchBusy = true
    switchMsg = ''
    try {
      const res = await switchNetworkProfile(target)
      if (!res || !res.ok) {
        switchMsg = res?.data?.error ?? 'Could not switch'
        return
      }
      if (res.data.daemonLive && res.data.url) {
        window.location.href = res.data.url
        return
      }
      switchMsg = `Switched profile (port ${res.data.port})`
    } finally {
      switchBusy = false
    }
  }

  async function runBackup() {
    backingUp = true
    try {
      const r = await operatorFetch('POST', '/v1/autonomy/backup', {}, 'Create encrypted backup')
      if (r && r.ok) {
        onToast('Backup created')
        await onRefresh()
      }
    } finally {
      backingUp = false
    }
  }

  async function joinHub(url: string) {
    const clean = url.trim()
    if (!clean || hubBusy) return
    hubBusy = clean
    try {
      const r = await operatorFetch('POST', '/v1/hubs', { url: clean }, `Connect ${shortHost(clean)}`)
      if (r && r.ok) {
        addHubUrl = ''
        onToast(`Connected ${shortHost(clean)}`)
        await Promise.all([loadExtras(), onRefresh()])
      }
    } finally {
      hubBusy = ''
    }
  }

  async function leaveHub(url: string) {
    if (hubBusy) return
    hubBusy = url
    try {
      const r = await operatorFetch('DELETE', `/v1/hubs?url=${encodeURIComponent(url)}`, undefined, `Disconnect ${shortHost(url)}`)
      if (r && r.ok) {
        onToast(`Disconnected ${shortHost(url)}`)
        await Promise.all([loadExtras(), onRefresh()])
      }
    } finally {
      hubBusy = ''
    }
  }
</script>

<div class="sheet-body">
  <div class="sec">
    <div class="row-hd">
      <div class="cedar-title">
        <strong>Appearance</strong>
        <span class="xs mut">
          {themePref === 'system' ? `Following system (${resolvedTheme})` : themePref === 'light' ? 'Light theme active' : 'Dark theme active'}
        </span>
      </div>
      <div class="seg" role="group" aria-label="Theme preference">
        <button
          type="button"
          class:on={themePref === 'system'}
          aria-pressed={themePref === 'system'}
          onclick={() => onChangeTheme('system')}
        >System</button>
        <button
          type="button"
          class:on={themePref === 'light'}
          aria-pressed={themePref === 'light'}
          onclick={() => onChangeTheme('light')}
        >Light</button>
        <button
          type="button"
          class:on={themePref === 'dark'}
          aria-pressed={themePref === 'dark'}
          onclick={() => onChangeTheme('dark')}
        >Dark</button>
      </div>
    </div>
  </div>

  {#if keyLifecycle}
    <section class="sec" aria-label="Signing key lifecycle" data-testid="key-lifecycle-section">
      <div class="row-hd">
        <div class="cedar-title">
          <strong>Key lifecycle</strong>
          <span class="xs mut">Author signing epochs &amp; CLKA v3 confidentiality envelope</span>
        </div>
        <span class="xs mono ok">Epoch #{keyLifecycle.activeEpoch} · Active</span>
      </div>

      <div class="kl-meta xs mono mut">
        <span>{keyLifecycle.scheme}</span>
        <span aria-hidden="true">·</span>
        <span>Key {keyLifecycle.activePubPrefix}</span>
        {#if keyLifecycle.revokedEpochs.length > 0}
          <span aria-hidden="true">·</span>
          <span class="bad">{keyLifecycle.revokedEpochs.length} revoked</span>
        {/if}
      </div>

      <div class="kl-acts">
        <button
          type="button"
          class="btn-ghost"
          data-testid="rotate-key-btn"
          disabled={keyBusy}
          onclick={() => void rotateSigningKey()}
        >
          {keyBusy ? 'Working…' : 'Rotate key'}
        </button>
        <button
          type="button"
          class="btn-danger-ghost"
          data-testid="revoke-key-btn"
          disabled={keyBusy}
          onclick={() => void revokeSigningKey()}
        >
          Revoke Epoch #{keyLifecycle.activeEpoch}
        </button>
      </div>

      <div class="cedar-group" data-testid="key-horizon-quorum">
        <div class="row-hd">
          <div class="cedar-title">
            <span class="grp-lbl">Deprecation horizon (δᵢ)</span>
            <span class="xs mut">Auto-rotate window before epoch expires</span>
          </div>
          <div class="seg" role="group" aria-label="Key deprecation horizon">
            {#each [14, 30, 90] as days (days)}
              <button
                type="button"
                class:on={deprecationHorizonDays === days}
                disabled={govBusy}
                onclick={() => setDeprecationHorizon(days)}
              >{days}d</button>
            {/each}
          </div>
        </div>
        <div class="row-hd">
          <div class="cedar-title">
            <span class="grp-lbl">Quorum co-signers (MuSig2)</span>
            <span class="xs mono mut">
              {(governance?.quorumCoSigners ?? ['ops-lead@nektar.run', 'sec-audit@nektar.run', 'legal@nektar.run']).slice(0, quorumTotal).join(' · ')}
            </span>
          </div>
          <div class="seg" role="group" aria-label="Quorum co-signer threshold">
            <button
              type="button"
              class:on={quorumRequired === 1 && quorumTotal === 1}
              disabled={govBusy}
              onclick={() => setQuorumThreshold(1, 1)}
            >1-of-1</button>
            <button
              type="button"
              class:on={quorumRequired === 2 && quorumTotal === 3}
              disabled={govBusy}
              onclick={() => setQuorumThreshold(2, 3)}
            >2-of-3</button>
            <button
              type="button"
              class:on={quorumRequired === 3 && quorumTotal === 5}
              disabled={govBusy}
              onclick={() => setQuorumThreshold(3, 5)}
            >3-of-5</button>
          </div>
        </div>
      </div>

      {#if keyLifecycle.events.length > 0}
        <div class="hl-list" role="list" aria-label="Key epoch history">
          {#each keyLifecycle.events.slice(0, 5) as ev (ev.id)}
            <div class="hl-row" role="listitem">
              <div class="hl-main">
                <span class="mono xs ink2">Epoch #{ev.epoch}</span>
                <span class="mut2 xs">·</span>
                <span
                  class="xs"
                  class:ok={ev.action === 'created'}
                  class:amber={ev.action === 'rotated'}
                  class:bad={ev.action === 'revoked'}
                >
                  {ev.action === 'created' ? 'Created' : ev.action === 'rotated' ? 'Rotated' : 'Revoked'}
                </span>
                <span class="xs mut hl-reason">{ev.reason}</span>
              </div>
              <span class="mono xs mut num">{agoUnix(ev.at)}</span>
            </div>
          {/each}
        </div>
      {/if}
    </section>
  {/if}

  <section class="sec" aria-label="Access audit log" data-testid="access-audit-section">
    <div class="row-hd">
      <div class="cedar-title">
        <strong>Access audit log</strong>
        <span class="xs mut">Every recall, clearance decision &amp; SPV-before-decrypt check</span>
      </div>
      <span class="xs mono mut num">{accessAudit.length} events</span>
    </div>

    {#if accessAudit.length > 0}
      <div class="hl-list audit-scroll" role="list" aria-label="Recent memory access events">
        {#each accessAudit.slice(0, 12) as entry (entry.id)}
          {@const callerTier = clearanceTierForLevel(entry.callerClearance)}
          {@const reqTier = clearanceTierForLevel(entry.requiredClearance)}
          <div class="hl-row audit-row" role="listitem" data-testid="access-audit-row">
            <div class="audit-left">
              <div class="hl-main">
                <strong class="xs">{entry.actor}</strong>
                <span class="mut2 xs">·</span>
                <span class="mono xs ink2">
                  {prettyMemoryName(entry.shard)}{entry.seq ? ` #${entry.seq}` : ''}
                </span>
              </div>
              <div class="xs mut audit-sub">
                <span>{callerTier.label} → {reqTier.label}</span>
                {#if entry.detail}
                  <span aria-hidden="true">·</span>
                  <span>{entry.detail}</span>
                {/if}
              </div>
            </div>
            <div class="audit-right">
              <span
                class="xs mono"
                class:ok={entry.outcome === 'allowed'}
                class:amber={entry.outcome === 'blocked_spv'}
                class:bad={entry.outcome === 'blocked_clearance'}
              >
                {entry.outcome === 'allowed'
                  ? 'Allowed'
                  : entry.outcome === 'blocked_spv'
                    ? 'Blocked · SPV'
                    : 'Blocked · Clearance'}
              </span>
              <span class="mono xs mut num">{agoUnix(entry.at)}</span>
            </div>
          </div>
        {/each}
      </div>
    {:else}
      <p class="xs mut">No memory access events recorded yet.</p>
    {/if}
  </section>

  <form class="sec cedar-sec" onsubmit={saveCedarPolicy} data-testid="governance-policy-section">
    <div class="row-hd">
      <div class="cedar-title">
        <strong>Governance · Cedar ∧ PolicyDAG</strong>
        <span class="xs mut">Jurisdiction rule packs, conflict detector &amp; fail-closed limits</span>
      </div>
      <code class="mono xs hash-tag" title={liveCombinedPolicyHash} data-testid="combined-policy-hash">
        H(C‖P): {shortHash(liveCombinedPolicyHash, 8, 4)}
      </code>
    </div>

    <div class="cedar-group" data-testid="jurisdiction-packs-group">
      <div class="row-hd">
        <span class="grp-lbl">Active jurisdiction rule packs</span>
        <span class="xs mono" class:ok={policyConflicts.length === 0} class:bad={policyConflicts.length > 0}>
          {policyConflicts.length === 0
            ? `✓ ${activeJurisdictions.length} pack${activeJurisdictions.length === 1 ? '' : 's'} · 0 conflicts`
            : `${policyConflicts.length} policy conflict${policyConflicts.length === 1 ? '' : 's'}`}
        </span>
      </div>
      <div class="jur-grid" role="group" aria-label="Jurisdiction compliance packs">
        {#each JURISDICTION_PACKS as pack (pack.id)}
          {@const active = activeJurisdictions.includes(pack.id)}
          <button
            type="button"
            class="jur-btn"
            class:on={active}
            aria-pressed={active}
            disabled={govBusy}
            data-testid={`jur-toggle-${pack.id}`}
            onclick={() => toggleJurisdiction(pack.id)}
          >
            <span class="jur-head">
              <strong>{pack.label}</strong>
              <span class="mono xs" class:ok={active} class:mut={!active}>{active ? 'Active' : 'Off'}</span>
            </span>
            <span class="xs mut">{pack.summary}</span>
          </button>
        {/each}
      </div>

      {#if policyConflicts.length > 0}
        <div class="conflict-box" role="alert" data-testid="policy-conflict-alert">
          <div class="row-hd">
            <strong class="xs bad">PolicyDAG conflict detected</strong>
            <button type="button" class="link-acc xs" onclick={autoResolvePolicyConflicts}>
              Auto-resolve draft →
            </button>
          </div>
          {#each policyConflicts as c (c.id)}
            <div class="conflict-row xs">
              <span class="mono" class:bad={c.severity === 'error'} class:amber={c.severity === 'warn'}>
                {c.severity === 'error' ? 'BLOCK' : 'WARN'}
              </span>
              <span class="ink2">{c.ruleA} ↔ {c.ruleB}</span>
              <span class="mut">— {c.message}</span>
            </div>
          {/each}
        </div>
      {/if}
    </div>

    <div class="cedar-group">
      <span class="grp-lbl">Roles</span>
      <div class="chk-row">
        <label class="chk">
          <input type="checkbox" bind:checked={roleBuyer} />
          <span class="sm">Buyer (acquire capsules &amp; run boxes)</span>
        </label>
        <label class="chk">
          <input type="checkbox" bind:checked={roleSeller} />
          <span class="sm">Seller (list shelf &amp; fill bids)</span>
        </label>
      </div>
    </div>

    <div class="cedar-group">
      <span class="grp-lbl">Spending caps (sats)</span>
      <div class="cap-grid">
        <label class="fld">
          <span class="xs mut">Max / deal</span>
          <input type="number" min="1" class="in num" bind:value={maxPerDeal} aria-label="Max per deal (sats)" />
        </label>
        <label class="fld">
          <span class="xs mut">Max / day</span>
          <input type="number" min="1" class="in num" bind:value={maxPerDay} aria-label="Max per day (sats)" />
        </label>
        <label class="fld">
          <span class="xs mut">Zero-conf max</span>
          <input type="number" min="0" class="in num" bind:value={zeroConfMax} aria-label="Zero-conf max (sats)" />
        </label>
      </div>
    </div>

    <div class="cedar-group">
      <label class="fld">
        <span class="grp-lbl">Hyperpersonalization · Preferred domains</span>
        <input
          type="text"
          class="in"
          bind:value={domainsText}
          placeholder="postgres, sre, compliance"
          aria-label="Preferred domains"
        />
      </label>
      <div class="row-hd">
        <span class="xs mut">Default Quote Book ranking</span>
        <div class="seg" role="group" aria-label="Default Quote Book ranking">
          <button
            type="button"
            class:on={sortPreference === 'policy_fit'}
            onclick={() => (sortPreference = 'policy_fit')}
          >Policy Fit</button>
          <button
            type="button"
            class:on={sortPreference === 'best_price'}
            onclick={() => (sortPreference = 'best_price')}
          >Price</button>
          <button
            type="button"
            class:on={sortPreference === 'domain_first'}
            onclick={() => (sortPreference = 'domain_first')}
          >Domain</button>
        </div>
      </div>
    </div>

    <div class="cedar-group">
      <span class="grp-lbl">Privacy &amp; integrity guardrails</span>
      <div class="row-hd">
        <span class="xs mut">Outbound PII / secret scrubber</span>
        <div class="seg" role="group" aria-label="Outbound PII scrubber mode">
          <button
            type="button"
            class:on={piiScrubMode === 'redact'}
            onclick={() => (piiScrubMode = 'redact')}
          >Redact</button>
          <button
            type="button"
            class:on={piiScrubMode === 'block'}
            onclick={() => (piiScrubMode = 'block')}
          >Block</button>
        </div>
      </div>
      <label class="chk">
        <input type="checkbox" bind:checked={requireAnchored} />
        <span class="sm">Require cryptographically sealed memories</span>
      </label>
      <label class="chk" class:danger-chk={killSwitch}>
        <input type="checkbox" bind:checked={killSwitch} />
        <span class="sm">Kill switch — pause all autonomous trading</span>
      </label>
    </div>

    <div class="cedar-dsl-box">
      <div class="row-hd">
        <span class="grp-lbl">Live AWS Cedar DSL preview</span>
        <button type="button" class="link-acc xs" onclick={() => void copyCedarDsl()}>Copy Cedar</button>
      </div>
      <pre class="cedar-code mono" data-testid="cedar-dsl-preview">{liveCedarDsl}</pre>
    </div>

    <div class="row-hd cedar-foot">
      <span class="xs" class:amber={policyDirty} class:mut={!policyDirty}>
        {policyDirty ? 'Unsaved draft — commit to update Market & SpendGuard' : 'Committed & enforced across Market'}
      </span>
      <button type="submit" class="btn-pri" disabled={policyBusy}>
        {policyBusy ? 'Committing…' : 'Save & commit policy'}
      </button>
    </div>
  </form>

  <section class="sec zk-sec" aria-label="Custody and Zero-Knowledge readiness">
    <div class="row-hd">
      <div class="cedar-title">
        <strong>Custody &amp; Zero-Knowledge Readiness</strong>
        <span class="xs mut">Signing boundary &amp; experimental ZK circuit posture</span>
      </div>
      <span
        class="xs mono"
        class:mut={!zkEnabled}
        class:amber={zkEnabled && !zk?.externalAuditCompleted}
        class:ok={zkEnabled && Boolean(zk?.externalAuditCompleted)}
      >
        {#if !zkEnabled}
          Experimental · Disabled
        {:else if zk?.externalAuditCompleted}
          Experimental · Audited
        {:else}
          Experimental · Unaudited
        {/if}
      </span>
    </div>

    <div class="cedar-group">
      <div class="row-hd">
        <span class="grp-lbl">Key custody · BRC-100</span>
        <span
          class="xs mono"
          class:ok={Boolean(brc100?.connected && brc100?.networkMatched)}
          class:amber={!brc100?.connected}
          class:bad={Boolean(brc100?.connected && !brc100?.networkMatched)}
        >
          {#if brc100?.connected && brc100?.networkMatched}
            Connected · {brc100.provider ?? 'BSV Desktop'}
          {:else if brc100?.connected}
            Network mismatch
          {:else}
            Disconnected · Read-only browse
          {/if}
        </span>
      </div>
      <div class="row-hd">
        <span class="xs mut">
          Signing keys stay inside the isolated wallet boundary (embedded SQLite BRC-100 or loopback <code class="mono">{brc100?.endpoint ?? 'http://127.0.0.1:3321'}</code>).
        </span>
        {#if onOpenWallet}
          <button type="button" class="link-acc" onclick={onOpenWallet}>Wallet &amp; limits →</button>
        {/if}
      </div>
    </div>

    <div class="cedar-group" data-testid="zk-determinism-controls">
      <div class="row-hd">
        <span class="grp-lbl">Privacy &amp; Deterministic Retrieval</span>
        {#if governance?.recursiveZkRoot}
          <code class="mono xs mut" title={governance.recursiveZkRoot}>
            ZKRoot {shortHash(governance.recursiveZkRoot, 8, 4)}
          </code>
        {/if}
      </div>
      <label class="chk">
        <input
          type="checkbox"
          checked={privateZkDefault}
          disabled={govBusy}
          data-testid="toggle-private-zk-default"
          onchange={(e) => {
            privateZkDefault = e.currentTarget.checked
            void saveGovernancePatch(
              { privateZkDefault },
              privateZkDefault ? 'Private ZK clearance enabled by default' : 'Standard clearance proofs active by default'
            )
          }}
        />
        <span class="sm">Private ZK clearance by default (hide tier on receipts &amp; buys)</span>
      </label>
      <label class="chk">
        <input
          type="checkbox"
          checked={deterministicRetrieval}
          disabled={govBusy}
          data-testid="toggle-deterministic-retrieval"
          onchange={(e) => {
            deterministicRetrieval = e.currentTarget.checked
            void saveGovernancePatch(
              { deterministicRetrieval },
              deterministicRetrieval ? 'Pinned snapshot & embedder active' : 'Dynamic retrieval enabled'
            )
          }}
        />
        <span class="sm">Deterministic retrieval · Pin snapshot &amp; embedder</span>
      </label>
      <div class="zk-meta xs mono mut">
        <span>Embedder <code class="ink2">{governance?.pinnedEmbedderId ?? 'bge-small-en-v1.5@sha256:9f2a'}</code></span>
        {#if governance?.pinnedSnapshotRoot}
          <span class="mut2">·</span>
          <span>Snapshot <code class="ink2">{shortHash(governance.pinnedSnapshotRoot, 8, 4)}</code></span>
        {/if}
      </div>
      <label class="chk">
        <input
          type="checkbox"
          checked={strictGroundedProxy}
          disabled={govBusy}
          data-testid="toggle-strict-proxy"
          onchange={(e) => {
            strictGroundedProxy = e.currentTarget.checked
            void saveGovernancePatch(
              { strictGroundedProxy },
              strictGroundedProxy ? 'Strict grounded L0 proxy enforced' : 'Permissive L0 proxy mode enabled'
            )
          }}
        />
        <span class="sm">Strict grounded L0 proxy (block unsealed/ungrounded claims)</span>
      </label>
    </div>

    <div class="cedar-group" data-testid="zk-experimental-optin">
      <div class="row-hd">
        <label class="chk">
          <input
            type="checkbox"
            checked={zkEnabled}
            disabled={zkBusy}
            onchange={(e) => void toggleZkEnabled(e.currentTarget.checked)}
          />
          <span class="sm">Enable experimental ZK (Gear 1 PLONK &amp; Gear 2 Groth16)</span>
        </label>
        <span class="mono xs" class:amber={zkEnabled} class:mut={!zkEnabled}>
          {zkEnabled ? 'Experimental · On' : 'Experimental · Off'}
        </span>
      </div>
      <p class="xs mut">
        {#if zkEnabled}
          Opted in on this node. Gear 1 (BN254 PLONK) and Gear 2 (BN254 Groth16) are experimental and unaudited — Mainnet production proving stays blocked until external audit and Phase-2 ceremony completion.
        {:else}
          Disabled by default. Standard BSV Merkle SPV receipts, offline <code class="mono">.receipt.json</code> verification, and Capsule Market trades run without ZK circuit overhead. Opt in here or pass <code class="mono">--enable-zk</code> / <code class="mono">NEKTAR_ENABLE_ZK=1</code>.
        {/if}
      </p>
    </div>

    {#if zkEnabled}
      <div class="zk-details" transition:slide={accordionSlide(190)}>
        {#if zk?.gear1Plonk}
          <div class="cedar-group" data-testid="zk-gear1-card">
            <div class="row-hd">
              <span class="grp-lbl">Gear 1 · {zk.gear1Plonk.scheme} (Experimental)</span>
              <span class="xs mono" class:amber={zk.gear1Plonk.auditStatus !== 'audited'} class:ok={zk.gear1Plonk.auditStatus === 'audited'}>
                {zk.gear1Plonk.srsMode === 'dev' ? 'Dev SRS · Unaudited' : 'Universal SRS · Audited'}
              </span>
            </div>
            <div class="zk-meta xs mono num">
              <span>KZG SRS <code class="ink2">{shortHash(zk.gear1Plonk.srsSha256, 10, 6)}</code></span>
              <span class="mut2">·</span>
              <span class="amber">{zk.gear1Plonk.mainnetAllowed ? 'Mainnet enabled' : 'Testnet allowed · Mainnet blocked'}</span>
            </div>
            <p class="xs mut">
              Circuits: {zk.gear1Plonk.circuits.join(' · ')}
            </p>
          </div>
        {/if}

        {#if zk?.gear2Groth16}
          <div class="cedar-group" data-testid="zk-gear2-card">
            <div class="row-hd">
              <span class="grp-lbl">Gear 2 · {zk.gear2Groth16.scheme} (Experimental)</span>
              <span class="xs mono num" class:amber={zk.gear2Groth16.auditStatus !== 'audited'} class:ok={zk.gear2Groth16.auditStatus === 'audited'}>
                {zk.gear2Groth16.ceremonyContributors} / {zk.gear2Groth16.requiredContributors} contributors · {zk.gear2Groth16.vkMode === 'dev' ? 'Dev VK' : 'Ceremony VK'}
              </span>
            </div>
            <div class="zk-meta xs mono">
              <span>Covenant <code class="ink2">{zk.gear2Groth16.covenantName}</code></span>
              <span class="mut2">·</span>
              <span class="amber">{zk.gear2Groth16.mainnetAllowed ? 'Mainnet enabled' : 'Unaudited · Mainnet blocked'}</span>
            </div>
            <p class="xs mut">
              Requires ≥ {zk.gear2Groth16.requiredContributors} independent Phase-2 MPC ceremony contributors and an external cryptographic audit before Mainnet covenant settlement.
            </p>
          </div>
        {/if}

        <div class="zk-toggle-row">
          <label class="chk">
            <input
              type="checkbox"
              checked={zkStrictChecked}
              disabled={isMain || zkBusy}
              onchange={(e) => void toggleZkStrict(e.currentTarget.checked)}
            />
            <span class="sm">Block unaudited dev ZK proofs</span>
          </label>
          <span class="xs mut">
            {isMain
              ? 'Permanently enforced on Mainnet (fail-closed).'
              : zkStrictChecked
                ? 'Active: Gear 1 Dev SRS and Gear 2 Dev VK receipts fail verification.'
                : 'Testnet dev proofs verify with an explicit unaudited experimental warning.'}
          </span>
        </div>
      </div>
    {/if}
  </section>

  <div class="sec">
    <strong>Environment</strong>
    <p class="mut sm">
      Currently running on <strong>{isMain ? 'Live network (:18420)' : 'Sandbox network (:18430)'}</strong> · {live ? 'Connected' : 'Reconnecting'}
    </p>

    <div class="net-row">
      {#if isMain}
        <button type="button" class="btn-ghost" disabled={switchBusy} onclick={() => void switchNet('test')}>
          Switch to sandbox (:18430)
        </button>
      {:else}
        <button type="button" class="btn-pri" disabled={switchBusy} onclick={() => void switchNet('main')}>
          Switch to live (:18420)
        </button>
      {/if}
    </div>
    {#if switchMsg}<span class="amber sm">{switchMsg}</span>{/if}
  </div>

  <div class="sec">
    <strong>Smart search</strong>
    <p class="mut sm">
      {#if embedActive}
        Using {embedModel} ({embedPct}% indexed).
      {:else}
        Full-text &amp; graph search active. Connect local Ollama for multilingual semantic recall.
      {/if}
    </p>
  </div>

  <div class="sec">
    <div class="row-hd">
      <strong>Encrypted backups</strong>
      {#if s.autonomy?.backup?.configured}
        <button type="button" class="btn-ghost" disabled={backingUp} onclick={() => void runBackup()}>
          {backingUp ? 'Backing up…' : 'Backup now'}
        </button>
      {/if}
    </div>
    <p class="mut sm">
      {#if s.autonomy?.backup?.configured}
        {s.autonomy.backup.totalBackups} snapshots{#if s.autonomy.backup.lastSizeBytes} · {fmtBytes(s.autonomy.backup.lastSizeBytes)}{/if}
      {:else}
        Set <code class="mono">NEKTAR_BACKUP_DIR</code> to enable automatic encrypted backups.
      {/if}
    </p>
  </div>

  {#if marketEnabled}
    <div class="sec">
      <div class="row-hd">
        <strong>Discovery hubs ({hubs.filter((h) => h.connected).length})</strong>
        {#if onOpenMetrics}
          <button type="button" class="link-acc" onclick={onOpenMetrics}>Hub metrics →</button>
        {/if}
      </div>
      <form
        class="inline-row"
        onsubmit={(e) => {
          e.preventDefault()
          void joinHub(addHubUrl)
        }}
      >
        <input type="url" class="in" bind:value={addHubUrl} placeholder="https://overlay.example.com" />
        <button type="submit" class="btn-ghost" disabled={!addHubUrl.trim() || Boolean(hubBusy)}>Add</button>
      </form>
      {#if hubs.length > 0}
        <div class="hub-list">
          {#each hubs as h (h.url)}
            <div class="hub-row">
              <span>{shortHost(h.url)}</span>
              {#if h.connected}
                <button type="button" class="link-mut" disabled={hubBusy === h.url} onclick={() => void leaveHub(h.url)}>Disconnect</button>
              {:else}
                <button type="button" class="link-acc" disabled={hubBusy === h.url || !h.reachable} onclick={() => void joinHub(h.url)}>Connect</button>
              {/if}
            </div>
          {/each}
        </div>
      {/if}
    </div>
  {/if}

  <div class="sec">
    <button type="button" class="fold-btn" onclick={() => (showDev = !showDev)}>
      {showDev ? 'Hide developer details ▾' : 'Developer details ▸'}
    </button>
    {#if showDev}
      <dl class="tech-kv mono">
        <dt>Identity</dt><dd>{shortHash(s.pub, 14, 10)}</dd>
        <dt>Metrics</dt>
        <dd>
          {#if onOpenMetrics}
            <button type="button" class="link-acc" onclick={onOpenMetrics}>Open Metrics dashboard →</button>
            <span class="mut"> · </span>
          {/if}
          <a class="link-acc" href="/v1/metrics" target="_blank" rel="noreferrer">/v1/metrics ↗</a>
        </dd>
      </dl>
      <button type="button" class="fold-btn" onclick={() => (showRaw = !showRaw)}>
        {showRaw ? 'Hide raw JSON ▾' : 'Inspect raw node state JSON ▸'}
      </button>
      {#if showRaw}
        <pre class="raw mono">{JSON.stringify(s, null, 2)}</pre>
      {/if}
    {/if}
  </div>
</div>

<style>
  .sheet-body {
    display: flex;
    flex-direction: column;
    gap: 1.1rem;
  }
  .sec {
    display: flex;
    flex-direction: column;
    gap: 0.5rem;
    padding-bottom: 0.9rem;
    border-bottom: 1px solid var(--line);
  }
  .sec:last-child {
    border-bottom: 0;
  }
  .sec p {
    margin: 0;
  }
  .row-hd,
  .net-row,
  .inline-row,
  .hub-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .chk {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    color: var(--ink2);
    cursor: pointer;
  }
  .chk input {
    accent-color: var(--amber);
    margin: 0;
  }
  .in {
    flex: 1;
    min-width: 150px;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 7px;
    color: var(--ink);
    padding: 0.4rem 0.65rem;
    font-size: var(--text-sm);
  }
  .hub-list {
    display: flex;
    flex-direction: column;
  }
  .hub-row {
    padding: 0.42rem 0;
    border-top: 1px solid var(--line);
    font-size: var(--text-sm);
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 7px;
    padding: 0.38rem 0.8rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-ghost {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 7px;
    padding: 0.36rem 0.75rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .link-acc,
  .link-mut,
  .fold-btn {
    background: none;
    border: 0;
    padding: 0;
    font-size: var(--text-sm);
    cursor: pointer;
    text-decoration: none;
    text-align: left;
  }
  .link-acc {
    color: var(--amber);
  }
  .link-mut,
  .fold-btn {
    color: var(--mut);
  }
  .tech-kv {
    margin: 0;
    display: grid;
    grid-template-columns: 76px minmax(0, 1fr);
    gap: 0.25rem 0.6rem;
    font-size: var(--text-sm);
  }
  .tech-kv dt {
    color: var(--mut2);
  }
  .tech-kv dd {
    margin: 0;
    color: var(--ink2);
  }
  .raw {
    margin: 0;
    padding: 0.65rem;
    max-height: 260px;
    overflow: auto;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: 12px;
    color: var(--ink2);
  }
  .sm {
    font-size: var(--text-sm);
  }
  .xs {
    font-size: 12px;
  }
  .mut {
    color: var(--mut);
  }
  .amber {
    color: var(--amber);
  }

  .cedar-sec {
    gap: 0.78rem;
  }
  .cedar-title {
    display: flex;
    flex-direction: column;
    gap: 0.12rem;
  }
  .hash-tag {
    padding: 0.16rem 0.48rem;
    border-radius: 5px;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    color: var(--ink2);
  }
  .cedar-group {
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
    padding: 0.65rem 0.75rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
  }
  .grp-lbl {
    font-size: 11px;
    font-weight: 700;
    letter-spacing: 0.05em;
    text-transform: uppercase;
    color: var(--mut);
  }
  .chk-row {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .cap-grid {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    gap: 0.5rem;
  }
  .cap-grid .in {
    min-width: 0;
    width: 100%;
    padding: 0.36rem 0.5rem;
  }
  .fld {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .seg {
    display: inline-flex;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 7px;
    padding: 2px;
    gap: 2px;
  }
  .seg button {
    background: transparent;
    border: 0;
    border-radius: 5px;
    color: var(--mut);
    font-size: 12px;
    padding: 0.22rem 0.55rem;
    cursor: pointer;
  }
  .seg button.on {
    background: var(--amber-soft);
    color: var(--ink);
    font-weight: 600;
  }
  .danger-chk {
    color: var(--bad);
  }
  .cedar-dsl-box {
    display: flex;
    flex-direction: column;
    gap: 0.38rem;
  }
  .cedar-code {
    margin: 0;
    padding: 0.72rem 0.8rem;
    max-height: 240px;
    overflow: auto;
    background: var(--code-bg);
    border: 1px solid var(--line2);
    border-radius: 8px;
    font-size: 11.5px;
    line-height: 1.5;
    color: var(--code-ink);
    white-space: pre-wrap;
    word-break: break-word;
  }
  .cedar-foot {
    padding-top: 0.15rem;
  }
  .zk-sec {
    gap: 0.65rem;
  }
  .zk-details {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .jur-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.45rem;
  }
  .jur-btn {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.16rem;
    text-align: left;
    padding: 0.5rem 0.6rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 7px;
    color: var(--ink);
    cursor: pointer;
    transition: border-color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .jur-btn:hover:not(:disabled) {
    border-color: var(--line2);
  }
  .jur-btn.on {
    border-color: var(--amber);
    background: var(--amber-soft);
  }
  .jur-head {
    display: flex;
    width: 100%;
    align-items: center;
    justify-content: space-between;
    gap: 0.4rem;
    font-size: 12.5px;
  }
  .conflict-box {
    display: flex;
    flex-direction: column;
    gap: 0.32rem;
    padding: 0.5rem 0.6rem;
    background: var(--bad-soft);
    border: 1px solid var(--bad-line);
    border-radius: 7px;
  }
  .conflict-row {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
    line-height: 1.4;
  }
  .zk-meta {
    display: flex;
    align-items: center;
    gap: 0.4rem;
    flex-wrap: wrap;
    color: var(--mut);
  }
  .zk-toggle-row {
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
    padding: 0.2rem 0.1rem 0;
  }
  .ok {
    color: var(--ok);
  }
  .bad {
    color: var(--bad);
  }
  .mut2 {
    color: var(--mut2);
  }
  .ink2 {
    color: var(--ink2);
  }
  .kl-meta {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.4rem;
  }
  .kl-acts {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.5rem;
  }
  .btn-danger-ghost {
    background: transparent;
    color: var(--bad);
    border: 1px solid var(--bad-line);
    border-radius: 7px;
    padding: 0.36rem 0.75rem;
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .btn-danger-ghost:hover:not(:disabled) {
    background: var(--bad-soft);
  }
  .btn-danger-ghost:disabled {
    opacity: 0.5;
    cursor: default;
  }
  .hl-list {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
    margin-top: 0.15rem;
  }
  .audit-scroll {
    max-height: 260px;
    overflow-y: auto;
  }
  .hl-row {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.6rem;
    padding: 0.45rem 0;
    border-bottom: 1px solid var(--line);
  }
  .hl-row:last-child {
    border-bottom: 0;
  }
  .hl-main {
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 0.32rem;
    min-width: 0;
  }
  .hl-reason {
    overflow: hidden;
    text-overflow: ellipsis;
  }
  .audit-row {
    align-items: flex-start;
  }
  .audit-left {
    display: flex;
    flex-direction: column;
    gap: 0.12rem;
    min-width: 0;
  }
  .audit-sub {
    display: flex;
    flex-wrap: wrap;
    gap: 0.32rem;
    line-height: 1.35;
  }
  .audit-right {
    display: flex;
    flex-direction: column;
    align-items: flex-end;
    gap: 0.1rem;
    flex-shrink: 0;
    white-space: nowrap;
  }
</style>
