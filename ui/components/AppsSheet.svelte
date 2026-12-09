<script lang="ts">
  import { onMount } from 'svelte'
  import type { DockClient } from '../lib/types'
  import { operatorFetch } from '../lib/api'

  interface Props {
    marketEnabled: boolean
    onDockChanged: () => void
    onOpenPlaygroundDocks?: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  type DetectResp = {
    clients: DockClient[]
    needsRepairCount?: number
    containerMode: boolean
    mcpUrl: string
    openaiProxy: string
    anthropicProxy: string
  }

  type ProbeResp = {
    ok?: boolean
    ttfcMs?: number
    stdio?: {
      ok?: boolean
      skipped?: boolean
      handshakeMs?: number
      toolCount?: number
      groundedAppUri?: string
      error?: string
    }
  }

  let { marketEnabled, onDockChanged, onOpenPlaygroundDocks, onToast }: Props = $props()

  let info = $state<DetectResp | null>(null)
  let loading = $state(false)
  let busyId = $state('')
  let probeLabel = $state('')
  let probeOk = $state<boolean | null>(null)
  let showManual = $state(false)
  let showOther = $state(false)

  const origin = typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:18430'
  const mcpUrl = $derived(info?.mcpUrl ?? `${origin}/mcp`)
  const mcpSnippet = $derived(JSON.stringify({ mcpServers: { nektar: { type: 'http', url: mcpUrl } } }, null, 2))
  const proxySnippet = $derived(
    `export OPENAI_BASE_URL="${info?.openaiProxy ?? `${origin}/v1/proxy/openai/v1`}"\nexport ANTHROPIC_BASE_URL="${info?.anthropicProxy ?? `${origin}/v1/proxy/anthropic`}"`
  )

  async function refresh() {
    loading = true
    try {
      const r = await fetch('/v1/dock/detect')
      if (r.ok) info = (await r.json()) as DetectResp
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void refresh()
  })

  async function toggleClient(id: string, uninstall: boolean, opts?: { disableHooks?: boolean; label?: string }) {
    busyId = id
    try {
      const actionLabel = opts?.label ?? (uninstall ? `Disconnect ${id}` : `Connect ${id}`)
      const payload: Record<string, unknown> = { client: id, uninstall }
      if (opts?.disableHooks !== undefined) payload.disableHooks = opts.disableHooks
      const r = await operatorFetch('POST', '/v1/dock/apply', payload, actionLabel)
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string; clients?: DockClient[] }
      if (!r.ok || j.error) {
        onToast(j.error ?? 'Could not update connection', true)
        return
      }
      if (j.clients && info) info = { ...info, clients: j.clients }
      else await refresh()
      onDockChanged()
      onToast(opts?.label ?? (uninstall ? `Disconnected ${id}` : `Connected ${id}`))
    } finally {
      busyId = ''
    }
  }

  async function testProbe() {
    busyId = 'probe'
    try {
      const r = await fetch('/v1/dock/probe', { method: 'POST' })
      const j = (await r.json().catch(() => ({}))) as ProbeResp
      if (!r.ok || !j.ok) {
        probeOk = false
        probeLabel = 'Probe failed'
        onToast(j.stdio?.error ? `MCP probe failed: ${j.stdio.error}` : 'MCP probe failed', true)
        return
      }
      probeOk = true
      if (j.stdio && !j.stdio.skipped && (j.stdio.toolCount ?? 0) > 0) {
        const ms = j.stdio.handshakeMs ?? j.ttfcMs ?? 1
        probeLabel = `MCP verified · ${j.stdio.toolCount} tools · ${ms}ms`
      } else {
        const ms = j.ttfcMs ?? 1
        probeLabel = `Healthy (${ms}ms)`
      }
      onToast(probeLabel)
      await refresh()
    } finally {
      busyId = ''
    }
  }

  async function copy(val: string, label: string) {
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast(`${label} copied`)
  }

  function formatSeenAgo(ms?: number): string {
    if (!ms || ms <= 0) return ''
    const sec = Math.max(0, Math.floor((Date.now() - ms) / 1000))
    if (sec < 45) return 'just now'
    const min = Math.floor(sec / 60)
    if (min < 60) return `${min}m ago`
    const hr = Math.floor(min / 60)
    if (hr < 24) return `${hr}h ago`
    return `${Math.floor(hr / 24)}d ago`
  }

  function isWarningHealth(health?: string): boolean {
    return health === 'needs_repair' || health === 'disabled'
  }

  const nativeInstallSnippet = [
    '# Repo-scoped team setup (.mcp.json + .agents/skills + .cursor/rules):',
    'nektar dock --project',
    '',
    '# Universal skill across 35+ agents (agentskills.io / vercel-labs/skills):',
    'npx skills add kryptokrates/nektar',
    '',
    '# Native Claude Code plugin (zero settings.json edits):',
    '/plugin marketplace add kryptokrates/nektar && /plugin install nektar',
    '',
    '# Native Gemini CLI extension:',
    'gemini extensions install https://github.com/kryptokrates/nektar',
  ].join('\n')

  const BUILDER_PRIORITY = ['claude', 'codex', 'openclaw', 'hermes', 'cursor', 'gemini', 'goose', 'cline', 'windsurf']
  function sortBuilderClients(list: DockClient[]): DockClient[] {
    return list.slice().sort((a, b) => {
      const aLive = a.health === 'verified' ? 0 : a.docked ? 1 : 2
      const bLive = b.health === 'verified' ? 0 : b.docked ? 1 : 2
      if (aLive !== bLive) return aLive - bLive
      const ar = BUILDER_PRIORITY.indexOf(a.id)
      const br = BUILDER_PRIORITY.indexOf(b.id)
      return (ar === -1 ? 99 : ar) - (br === -1 ? 99 : br)
    })
  }

  const detected = $derived(
    sortBuilderClients((info?.clients ?? []).filter((c) => c.detected || c.docked || c.health === 'skill_only'))
  )
  const others = $derived(
    sortBuilderClients((info?.clients ?? []).filter((c) => !c.detected && !c.docked && c.health !== 'skill_only'))
  )
  const repairCount = $derived(
    info?.needsRepairCount ?? detected.filter((c) => isWarningHealth(c.health)).length
  )

  function quickPromptFor(label: string): string {
    return `Use the nektar MCP tool to remember "My primary test command for this project is go test ./..." in memory "dev-notes", then call recall and groundedAnswer to verify it back to me.`
  }
</script>

<div class="sheet-body">
  <div class="top-row">
    <p class="sub">
      {marketEnabled
        ? 'Connected AI tools can save, recall, prove, and trade memories automatically.'
        : 'Connected AI tools share your private, verifiable memory automatically.'}
    </p>
    <div class="acts">
      {#if onOpenPlaygroundDocks}
        <button
          type="button"
          class="btn-ghost"
          data-testid="apps-verify-in-playground"
          onclick={() => onOpenPlaygroundDocks?.()}
        >
          Verify in Playground →
        </button>
      {/if}
      <button
        type="button"
        class="btn-ghost"
        class:probe-ok={probeOk === true}
        class:probe-err={probeOk === false}
        disabled={busyId === 'probe'}
        onclick={() => void testProbe()}
      >
        {busyId === 'probe' ? 'Probing MCP…' : probeLabel || 'Test MCP'}
      </button>
      {#if detected.length > 0 && !info?.containerMode}
        <button
          type="button"
          class="btn-pri"
          disabled={busyId !== ''}
          onclick={() => void toggleClient('auto', false, { label: repairCount > 0 ? 'Repaired & connected AI apps' : 'Connected all AI apps' })}
        >
          {repairCount > 0 ? `Repair & connect (${repairCount})` : 'Connect all'}
        </button>
      {/if}
    </div>
  </div>

  {#if loading && !info}
    <p class="mut sm">Scanning installed AI apps…</p>
  {:else if detected.length === 0}
    <p class="mut sm">No AI apps auto-detected on this computer. Expand Manual setup below to connect any MCP or SDK client.</p>
  {:else}
    <div class="rows">
      {#each detected as c (c.id)}
        {@const warn = isWarningHealth(c.health)}
        <div class="row">
          <div class="rm">
            <div class="rm-head">
              <strong>{c.label}</strong>
              {#if c.health === 'verified'}
                <span class="pill pill-ok">Live</span>
              {:else if c.health === 'disabled'}
                <span class="pill pill-warn">Disabled in Cursor</span>
              {:else if c.health === 'needs_repair'}
                <span class="pill pill-warn">Needs repair</span>
              {:else if c.health === 'skill_only'}
                <span class="pill pill-mut">Skill only</span>
              {:else if c.docked && c.requiresRestart}
                <span class="pill pill-mut">Restart app</span>
              {:else if c.docked}
                <span class="pill pill-mut">Configured</span>
              {/if}
              {#if c.pluginManaged}
                <span class="pill pill-mut">Plugin</span>
              {/if}
            </div>
            {#if c.health === 'verified'}
              <span class="mut sm">
                Verified via MCP{c.lastSeenAt ? ` · ${formatSeenAgo(c.lastSeenAt)}` : ''}{c.lastTool ? ` · ${c.lastTool}` : ''}
              </span>
            {:else if warn && c.issues && c.issues.length > 0}
              <span class="warn-txt sm">{c.issues[0]}</span>
            {:else if c.health === 'skill_only'}
              <span class="mut sm">{c.note ?? 'Skill installed in ~/.agents/skills · import MCP snippet in app'}</span>
            {:else if c.docked && c.requiresRestart}
              <span class="mut sm">Config written · restart {c.label} to load MCP tools</span>
            {:else if c.docked}
              <span class="mut sm">Configured · ready on next CLI session</span>
            {:else}
              <span class="mut sm">{c.binaryFound ? 'Installed on PATH · ready to connect' : 'Ready to connect'}</span>
            {/if}
          </div>
          <div class="row-acts">
            {#if c.docked}
              <button
                type="button"
                class="btn-ghost btn-sm"
                data-testid={`apps-copy-prompt-${c.id}`}
                title={`Copy a quick prompt to test Nektar inside ${c.label}`}
                onclick={() => void copy(quickPromptFor(c.label), `${c.label} test prompt`)}
              >
                Copy prompt
              </button>
            {/if}
            {#if c.id === 'claude' && c.docked && c.oneClick && !c.pluginManaged}
              <button
                type="button"
                class="btn-ghost btn-sm"
                title={c.hooksEnabled ? 'Disable Claude Code lifecycle hooks (MCP-only mode)' : 'Enable Claude Code auto-recall & session-save hooks'}
                disabled={busyId !== ''}
                onclick={() =>
                  void toggleClient('claude', false, {
                    disableHooks: Boolean(c.hooksEnabled),
                    label: c.hooksEnabled ? 'Claude Code: MCP-only mode' : 'Claude Code: hooks enabled',
                  })}
              >
                {c.hooksEnabled ? 'Hooks: On' : 'MCP only'}
              </button>
            {/if}
            {#if c.oneClick}
              {#if warn}
                <button
                  type="button"
                  class="btn-pri"
                  disabled={busyId !== ''}
                  onclick={() => void toggleClient(c.id, false, { label: `Repaired ${c.label}` })}
                >
                  Repair
                </button>
                <button
                  type="button"
                  class="btn-ghost"
                  disabled={busyId !== ''}
                  onclick={() => void toggleClient(c.id, true)}
                >
                  Disconnect
                </button>
              {:else}
                <button
                  type="button"
                  class={c.docked ? 'btn-ghost' : 'btn-pri'}
                  disabled={busyId !== ''}
                  onclick={() => void toggleClient(c.id, c.docked)}
                >
                  {c.docked ? 'Disconnect' : 'Connect'}
                </button>
              {/if}
            {:else if c.note}
              <button type="button" class="btn-ghost" onclick={() => void copy(c.note!, 'CLI command')}>Copy CLI</button>
            {/if}
          </div>
        </div>
      {/each}
    </div>
  {/if}

  {#if others.length > 0}
    <button type="button" class="fold-btn" onclick={() => (showOther = !showOther)}>
      {showOther ? 'Hide other supported apps ▾' : `Other supported apps (${others.length}) ▸`}
    </button>
    {#if showOther}
      <div class="rows">
        {#each others as c (c.id)}
          <div class="row">
            <div class="rm">
              <strong>{c.label}</strong>
              <span class="mut sm">{c.summary}</span>
            </div>
            {#if c.oneClick}
              <button type="button" class="btn-ghost" disabled={busyId !== ''} onclick={() => void toggleClient(c.id, false)}>Connect</button>
            {:else if c.note}
              <button type="button" class="btn-ghost" onclick={() => void copy(c.note!, 'CLI command')}>Copy</button>
            {/if}
          </div>
        {/each}
      </div>
    {/if}
  {/if}

  <button type="button" class="fold-btn" onclick={() => (showManual = !showManual)}>
    {showManual ? 'Hide manual MCP & proxy config ▾' : 'Manual MCP & API proxy ▸'}
  </button>

  {#if showManual}
    <div class="code-stack">
      <div class="cb-head">
        <span class="mut sm">Native &amp; team install (zero global patching)</span>
        <button type="button" class="link-btn" onclick={() => void copy(nativeInstallSnippet, 'Native install commands')}>Copy</button>
      </div>
      <pre class="code mono">{nativeInstallSnippet}</pre>

      <div class="cb-head">
        <span class="mut sm">MCP HTTP config</span>
        <button type="button" class="link-btn" onclick={() => void copy(mcpSnippet, 'MCP config')}>Copy</button>
      </div>
      <pre class="code mono">{mcpSnippet}</pre>

      <div class="cb-head">
        <span class="mut sm">OpenAI / Anthropic proxy (API-key SDKs only — not for OAuth CLIs)</span>
        <button type="button" class="link-btn" onclick={() => void copy(proxySnippet, 'Proxy env')}>Copy</button>
      </div>
      <pre class="code mono">{proxySnippet}</pre>
    </div>
  {/if}
</div>

<style>
  .sheet-body {
    display: flex;
    flex-direction: column;
    gap: 1rem;
  }
  .top-row {
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .sub {
    margin: 0;
    color: var(--mut);
    font-size: var(--text-sm);
  }
  .acts {
    display: flex;
    flex-wrap: wrap;
    gap: 0.5rem;
  }
  .rows {
    display: flex;
    flex-direction: column;
    border-top: 1px solid var(--line);
  }
  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.7rem 0;
    border-bottom: 1px solid var(--line);
  }
  .rm {
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
    min-width: 0;
  }
  .rm-head {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.45rem;
  }
  .rm strong {
    font-size: var(--text-body);
    font-weight: 600;
  }
  .row-acts {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.4rem;
    flex-shrink: 0;
  }
  @media (max-width: 520px) {
    .row {
      flex-direction: column;
      align-items: stretch;
      gap: 0.55rem;
    }
    .row-acts {
      justify-content: flex-start;
    }
  }
  .pill {
    display: inline-flex;
    align-items: center;
    border-radius: 999px;
    padding: 0.08rem 0.5rem;
    font-size: 11px;
    font-weight: 600;
    line-height: 1.4;
    white-space: nowrap;
  }
  .pill-ok {
    background: var(--ok-soft);
    border: 1px solid var(--ok-line);
    color: var(--ok-ink);
  }
  .pill-warn {
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    color: var(--amber-ink);
  }
  .pill-mut {
    background: var(--surf2);
    border: 1px solid var(--line2);
    color: var(--mut);
  }
  .warn-txt {
    color: var(--amber-ink);
  }
  .btn-sm {
    padding: 0.3rem 0.6rem;
    font-size: 12px;
  }
  .probe-ok {
    border-color: var(--ok-line);
    color: var(--ok-ink);
    background: var(--ok-soft);
  }
  .probe-err {
    border-color: var(--bad-line);
    color: var(--bad-ink);
    background: var(--bad-soft);
  }
  .fold-btn {
    width: fit-content;
    background: none;
    border: 0;
    padding: 0.25rem 0;
    color: var(--mut);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .fold-btn:hover {
    color: var(--ink);
  }
  .code-stack {
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
  }
  .cb-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
  }
  .code {
    margin: 0 0 0.4rem;
    padding: 0.65rem 0.75rem;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 8px;
    font-size: var(--text-sm);
    color: var(--ink2);
    overflow-x: auto;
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
  .btn-ghost:hover {
    border-color: var(--amber);
    color: var(--ink);
  }
  .link-btn {
    background: none;
    border: 0;
    padding: 0;
    color: var(--amber);
    font-size: var(--text-sm);
    cursor: pointer;
  }
  .sm {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
  }
</style>
