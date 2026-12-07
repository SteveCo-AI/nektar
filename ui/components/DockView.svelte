<script lang="ts">
  import { onMount } from 'svelte'
  import type { DockClient } from '../lib/types'
  import { operatorFetch } from '../lib/api'

  interface Props {
    marketEnabled?: boolean
    onDockChanged: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  type DetectResp = {
    clients: DockClient[]
    detectedCount: number
    dockedCount: number
    containerMode: boolean
    mcpUrl: string
    openaiProxy: string
    anthropicProxy: string
    a2aCard: string
    samplePrompt: string
  }

  let { marketEnabled = false, onDockChanged, onToast }: Props = $props()

  let info = $state<DetectResp | null>(null)
  let loading = $state(false)
  let busyId = $state('')
  let msg = $state('')
  let isErr = $state(false)
  let probeRes = $state<{ ok: boolean; ttfcMs?: number; count?: number } | null>(null)
  let copied = $state('')
  let showOther = $state(false)
  let showManual = $state(false)

  const origin = typeof window !== 'undefined' ? window.location.origin : 'http://127.0.0.1:18430'

  const proxySnippet = $derived(
    `export OPENAI_BASE_URL="${info?.openaiProxy ?? `${origin}/v1/proxy/openai/v1`}"\nexport ANTHROPIC_BASE_URL="${info?.anthropicProxy ?? `${origin}/v1/proxy/anthropic`}"`
  )
  const mcpUrl = $derived(info?.mcpUrl ?? `${origin}/mcp`)
  const mcpHttpJson = $derived(
    JSON.stringify(
      {
        mcpServers: {
          nektar: {
            type: 'http',
            url: mcpUrl
          }
        }
      },
      null,
      2
    )
  )
  const mcpStdioJson = $derived(
    JSON.stringify(
      {
        mcpServers: {
          nektar: {
            command: 'nektar',
            args: ['mcp']
          }
        }
      },
      null,
      2
    )
  )

  async function refresh() {
    loading = true
    try {
      const r = await fetch('/v1/dock/detect')
      if (r.ok) {
        const j = (await r.json()) as DetectResp
        info = j
        if (j.containerMode) showManual = true
      }
    } finally {
      loading = false
    }
  }

  onMount(() => {
    void refresh()
  })

  async function applyDock(client: string, uninstall = false) {
    busyId = client
    msg = ''
    isErr = false
    try {
      const r = await operatorFetch(
        'POST',
        '/v1/dock/apply',
        { client, uninstall },
        uninstall ? `Undock ${client}` : `Dock ${client}`
      )
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as {
        updated?: string[]
        errors?: string[]
        error?: string
        nextStep?: string
        clients?: DockClient[]
      }
      if (!r.ok || j.error) {
        isErr = true
        msg = j.error ?? `Dock failed (${r.status})`
        return
      }
      if (j.clients && info) {
        info = { ...info, clients: j.clients, dockedCount: j.clients.filter((c) => c.docked).length }
      } else {
        await refresh()
      }
      onDockChanged()
      if (j.errors?.length) {
        isErr = true
        msg = j.errors.join('; ')
      } else if (j.updated?.length) {
        msg = `${uninstall ? 'Undocked' : 'Connected'}: ${j.updated.join(', ')}. ${uninstall ? '' : (j.nextStep ?? '')}`
        onToast(uninstall ? `Undocked ${client}` : `Connected ${client}`)
      } else {
        msg = uninstall ? 'Already undocked.' : 'Already connected. Restart your IDE if tools are not visible yet.'
      }
    } finally {
      busyId = ''
    }
  }

  async function runProbe() {
    busyId = 'probe'
    try {
      const r = await fetch('/v1/dock/probe', { method: 'POST' })
      if (r.ok) {
        probeRes = await r.json()
        if (probeRes?.ok) onToast(`Memory probe healthy (${probeRes.ttfcMs}ms)`)
      }
    } finally {
      busyId = ''
    }
  }

  async function copy(id: string, text: string) {
    await navigator.clipboard.writeText(text).catch(() => {})
    copied = id
    onToast('Copied to clipboard')
    setTimeout(() => (copied = ''), 1500)
  }

  const detectedClients = $derived((info?.clients ?? []).filter((c) => c.detected || c.docked))
  const otherClients = $derived((info?.clients ?? []).filter((c) => !c.detected && !c.docked))
</script>

<div class="page">
  <header class="head">
    <div>
      <h1>Connect</h1>
      <p class="sub">Wire Claude, Cursor, Codex, Hermes, VS Code, or any SDK agent into this node's shared Memories. Reversible anytime.</p>
    </div>
    <div class="head-acts">
      <button type="button" class="btn-sec" onclick={runProbe} disabled={busyId === 'probe'}>
        {busyId === 'probe' ? 'Testing…' : probeRes?.ok ? `Healthy (${probeRes.ttfcMs}ms) ✓` : 'Test memory'}
      </button>
      {#if detectedClients.length > 0 && !info?.containerMode}
        <button type="button" class="btn-pri" onclick={() => void applyDock('auto', false)} disabled={busyId !== ''}>
          {busyId === 'auto' ? 'Connecting…' : 'Dock all detected'}
        </button>
      {/if}
    </div>
  </header>

  <div class="profile-strip">
    <span class="mut">Active MCP profile:</span>
    {#if marketEnabled}
      <strong class="amber">"agent" (10 tools)</strong>
      <span class="mut">remember, recall, groundedAnswer, verify, memory + ontology, market, box, network, node</span>
    {:else}
      <strong class="ok">"memory" (5 tools)</strong>
      <span class="mut">remember, recall, groundedAnswer, verify, memory · zero market noise</span>
    {/if}
  </div>

  {#if msg}
    <div class="notice" class:err={isErr}>{msg}</div>
  {/if}

  {#if info?.containerMode}
    <div class="notice warn">
      This daemon is running inside a container, so it cannot edit host IDE files directly. Run <code>nektar dock</code> on your workstation or use the <strong>SDK Proxy &amp; Manual MCP</strong> section below.
    </div>
  {:else if loading && !info}
    <p class="mut">Scanning installed AI apps…</p>
  {:else}
    <section class="panel">
      <div class="phead">
        <h2>Detected on this machine</h2>
        <span class="mut sm-txt num">{info?.dockedCount ?? 0} connected · {detectedClients.length} found</span>
      </div>

      {#if detectedClients.length === 0}
        <div class="empty">
          No local AI app configs were auto-detected. Run <code>nektar dock &lt;app&gt;</code> or pick an app below.
        </div>
      {:else}
        <div class="rows">
          {#each detectedClients as c (c.id)}
            <div class="row">
              <div class="rinfo">
                <div class="rtop">
                  <strong>{c.label}</strong>
                  <span class="mut sm-txt">· {c.tierLabel}</span>
                  <span class="st" class:ok={c.docked} class:amber={!c.docked}>
                    {c.docked ? 'Connected ✓' : 'Ready'}
                  </span>
                </div>
                <p class="rdesc">{c.summary}</p>
                <code class="rpath mono">{c.configPath}</code>
              </div>
              <div class="ract">
                {#if c.oneClick}
                  {#if c.docked}
                    <button type="button" class="btn-sec sm" onclick={() => void applyDock(c.id, true)} disabled={busyId !== ''}>
                      Undock
                    </button>
                  {:else}
                    <button type="button" class="btn-pri sm" onclick={() => void applyDock(c.id, false)} disabled={busyId !== ''}>
                      Connect
                    </button>
                  {/if}
                {:else if c.note}
                  <button type="button" class="btn-sec sm" onclick={() => void copy(c.id, c.note!)}>
                    {copied === c.id ? 'Copied ✓' : 'Copy CLI'}
                  </button>
                {/if}
              </div>
            </div>
          {/each}
        </div>
      {/if}
    </section>

    {#if otherClients.length > 0}
      <section class="panel">
        <button type="button" class="phead clickable" onclick={() => (showOther = !showOther)}>
          <h2>Other supported AI apps ({otherClients.length})</h2>
          <span class="mut sm-txt">{showOther ? 'Hide ▾' : 'Show ▸'}</span>
        </button>
        {#if showOther}
          <div class="rows">
            {#each otherClients as c (c.id)}
              <div class="row compact">
                <div class="rinfo">
                  <strong>{c.label}</strong>
                  <span class="mut sm-txt">· {c.tierLabel}</span>
                </div>
                <button
                  type="button"
                  class="btn-sec sm"
                  disabled={busyId !== ''}
                  onclick={() => (c.oneClick ? void applyDock(c.id, false) : void copy(c.id, c.note ?? `nektar dock ${c.id}`))}
                >
                  {c.oneClick ? 'Connect' : copied === c.id ? 'Copied ✓' : 'Copy CLI'}
                </button>
              </div>
            {/each}
          </div>
        {/if}
      </section>
    {/if}

    {#if info?.samplePrompt}
      <section class="panel pad">
        <div class="phead-inline">
          <h2>Verify right after restarting your AI app</h2>
          <button type="button" class="btn-sec sm" onclick={() => void copy('prompt', info!.samplePrompt)}>
            {copied === 'prompt' ? 'Copied ✓' : 'Copy prompt'}
          </button>
        </div>
        <p class="prompt-txt">"{info.samplePrompt}"</p>
      </section>
    {/if}
  {/if}

  <!-- Progressive Disclosure: Zero-code SDK Proxy + Manual MCP & A2A -->
  <section class="panel">
    <button type="button" class="phead clickable" onclick={() => (showManual = !showManual)}>
      <h2>SDK Proxy &amp; Manual MCP / A2A</h2>
      <span class="mut sm-txt">{showManual ? 'Hide ▾' : 'OpenAI/Anthropic proxy, HTTP MCP & stdio JSON ▸'}</span>
    </button>

    {#if showManual}
      <div class="manual-body">
        <div class="sub-sec">
          <h3>Drop-in OpenAI &amp; Anthropic L0 Proxy</h3>
          <p class="mut sm-txt">Zero code changes: every prompt recalls verified local Memories automatically. Opt into raw turn capture via <code>X-Nektar-Capture: 1</code>.</p>
          <div class="code-box">
            <pre class="mono">{proxySnippet}</pre>
            <button type="button" class="btn-pri sm" onclick={() => void copy('proxy', proxySnippet)}>
              {copied === 'proxy' ? 'Copied ✓' : 'Copy'}
            </button>
          </div>
        </div>

        <div class="sub-sec">
          <h3>Streamable HTTP MCP (recommended)</h3>
          <div class="code-box">
            <pre class="mono">{mcpHttpJson}</pre>
            <button type="button" class="btn-pri sm" onclick={() => void copy('mcphttp', mcpHttpJson)}>
              {copied === 'mcphttp' ? 'Copied ✓' : 'Copy JSON'}
            </button>
          </div>
          <div class="code-box">
            <pre class="mono">{mcpUrl}</pre>
            <button type="button" class="btn-sec sm" onclick={() => void copy('mcp', mcpUrl)}>
              {copied === 'mcp' ? 'Copied ✓' : 'Copy URL'}
            </button>
          </div>
        </div>

        <div class="sub-sec">
          <h3>Stdio fallback &amp; A2A</h3>
          <div class="code-box">
            <pre class="mono">{mcpStdioJson}</pre>
            <button type="button" class="btn-sec sm" onclick={() => void copy('mcpjson', mcpStdioJson)}>
              {copied === 'mcpjson' ? 'Copied ✓' : 'Copy JSON'}
            </button>
          </div>
          <p class="mut sm-txt">A2A Agent Card: <code>{info?.a2aCard ?? `${origin}/.well-known/agent.json`}</code></p>
        </div>
      </div>
    {/if}
  </section>
</div>

<style>
  .page {
    padding: 1.5rem 2rem 3rem;
    max-width: 960px;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.25rem;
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
    font-size: 14.5px;
    font-weight: 600;
    color: var(--ink);
  }
  h3 {
    margin: 0;
    font-size: 13.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .sub {
    margin: 0.25rem 0 0;
    color: var(--mut);
    max-width: 60ch;
  }
  .head-acts {
    display: flex;
    gap: 0.5rem;
    flex-wrap: wrap;
  }
  .profile-strip {
    display: flex;
    align-items: baseline;
    gap: 0.45rem;
    flex-wrap: wrap;
    padding: 0.62rem 0.9rem;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: 10px;
    font-size: var(--text-sm);
  }
  .panel {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius-lg);
    overflow: hidden;
  }
  .panel.pad {
    padding: 1.1rem 1.2rem;
    display: flex;
    flex-direction: column;
    gap: 0.75rem;
  }
  .phead {
    width: 100%;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.85rem 1.15rem;
    border: 0;
    border-bottom: 1px solid var(--line);
    background: transparent;
    text-align: left;
  }
  .phead.clickable {
    cursor: pointer;
    border-bottom: 0;
  }
  .phead-inline {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
  }
  .manual-body {
    padding: 0.9rem 1.15rem 1.15rem;
    border-top: 1px solid var(--line);
    display: flex;
    flex-direction: column;
    gap: 1.1rem;
  }
  .sub-sec {
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
  }
  .rows {
    display: flex;
    flex-direction: column;
  }
  .row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 1rem;
    padding: 0.9rem 1.15rem;
    border-top: 1px solid var(--line);
  }
  .row:first-child {
    border-top: 0;
  }
  .row.compact {
    padding: 0.68rem 1.15rem;
  }
  .rinfo {
    min-width: 0;
    flex: 1;
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
  }
  .rtop {
    display: flex;
    align-items: center;
    gap: 0.45rem;
    flex-wrap: wrap;
  }
  .st {
    font-size: 12.5px;
    font-weight: 600;
  }
  .rdesc {
    margin: 0;
    font-size: var(--text-sm);
    color: var(--mut);
  }
  .rpath {
    font-size: 12px;
    color: var(--mut2);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .ract {
    flex-shrink: 0;
  }
  .code-box {
    display: flex;
    align-items: flex-start;
    justify-content: space-between;
    gap: 0.75rem;
    padding: 0.75rem 0.9rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 9px;
  }
  .code-box pre {
    margin: 0;
    flex: 1;
    min-width: 0;
    font-size: var(--text-sm);
    color: var(--ink);
    white-space: pre-wrap;
    word-break: break-all;
  }
  .prompt-txt {
    margin: 0;
    padding: 0.75rem 0.9rem;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
    color: var(--ink2);
    font-size: var(--text-body);
  }
  .notice {
    padding: 0.75rem 1rem;
    border-radius: 9px;
    background: var(--ok-soft);
    border: 1px solid var(--ok-line);
    color: var(--ink);
    font-size: var(--text-sm);
  }
  .notice.warn {
    background: var(--amber-soft);
    border-color: var(--amber-line);
  }
  .notice.err {
    background: var(--bad-soft);
    border-color: var(--bad-line);
    color: #fecaca;
  }
  .empty {
    padding: 1.4rem 1.15rem;
    color: var(--mut);
    font-size: var(--text-sm);
  }
  .btn-pri {
    background: var(--amber);
    color: #161312;
    border: 0;
    border-radius: 8px;
    padding: 0.48rem 0.95rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
  }
  .btn-pri:disabled {
    opacity: 0.45;
    cursor: default;
  }
  .btn-sec {
    background: transparent;
    color: var(--ink2);
    border: 1px solid var(--line2);
    border-radius: 8px;
    padding: 0.44rem 0.82rem;
    font-size: var(--text-sm);
    font-weight: 500;
    cursor: pointer;
  }
  .btn-sec:hover:not(:disabled) {
    border-color: var(--amber);
    color: var(--ink);
  }
  .sm {
    padding: 0.34rem 0.72rem;
  }
  .sm-txt {
    font-size: var(--text-sm);
  }
  .mut {
    color: var(--mut);
    margin: 0;
  }
  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  code {
    color: var(--amber);
  }

  @media (max-width: 720px) {
    .page {
      padding: 1.1rem 1rem 2rem;
    }
    .row {
      flex-direction: column;
      align-items: flex-start;
    }
  }
</style>
