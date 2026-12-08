<script lang="ts">
  import { onMount } from 'svelte'
  import type { DockClient } from '../lib/types'
  import { operatorFetch } from '../lib/api'

  interface Props {
    marketEnabled: boolean
    onDockChanged: () => void
    onToast: (msg: string, isErr?: boolean) => void
  }

  type DetectResp = {
    clients: DockClient[]
    containerMode: boolean
    mcpUrl: string
    openaiProxy: string
    anthropicProxy: string
  }

  let { marketEnabled, onDockChanged, onToast }: Props = $props()

  let info = $state<DetectResp | null>(null)
  let loading = $state(false)
  let busyId = $state('')
  let probeMs = $state<number | null>(null)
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

  async function toggleClient(id: string, uninstall: boolean) {
    busyId = id
    try {
      const r = await operatorFetch('POST', '/v1/dock/apply', { client: id, uninstall }, uninstall ? `Disconnect ${id}` : `Connect ${id}`)
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string; clients?: DockClient[] }
      if (!r.ok || j.error) {
        onToast(j.error ?? 'Could not update connection', true)
        return
      }
      if (j.clients && info) info = { ...info, clients: j.clients }
      else await refresh()
      onDockChanged()
      onToast(uninstall ? `Disconnected ${id}` : `Connected ${id}`)
    } finally {
      busyId = ''
    }
  }

  async function testProbe() {
    busyId = 'probe'
    try {
      const r = await fetch('/v1/dock/probe', { method: 'POST' })
      if (r.ok) {
        const j = (await r.json()) as { ok?: boolean; ttfcMs?: number }
        if (j.ok) {
          probeMs = j.ttfcMs ?? 1
          onToast(`Healthy (${probeMs}ms)`)
        }
      }
    } finally {
      busyId = ''
    }
  }

  async function copy(val: string, label: string) {
    await navigator.clipboard.writeText(val).catch(() => {})
    onToast(`${label} copied`)
  }

  const detected = $derived((info?.clients ?? []).filter((c) => c.detected || c.docked))
  const others = $derived((info?.clients ?? []).filter((c) => !c.detected && !c.docked))
</script>

<div class="sheet-body">
  <div class="top-row">
    <p class="sub">
      {marketEnabled
        ? 'Connected AI tools can save, recall, prove, and trade memories automatically.'
        : 'Connected AI tools share your private, verifiable memory automatically.'}
    </p>
    <div class="acts">
      <button type="button" class="btn-ghost" disabled={busyId === 'probe'} onclick={() => void testProbe()}>
        {busyId === 'probe' ? 'Testing…' : probeMs !== null ? `Healthy (${probeMs}ms)` : 'Test'}
      </button>
      {#if detected.length > 0 && !info?.containerMode}
        <button type="button" class="btn-pri" disabled={busyId !== ''} onclick={() => void toggleClient('auto', false)}>
          Connect all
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
        <div class="row">
          <div class="rm">
            <strong>{c.label}</strong>
            <span class="mut sm">{c.docked ? 'Connected' : 'Ready to connect'}</span>
          </div>
          {#if c.oneClick}
            <button
              type="button"
              class={c.docked ? 'btn-ghost' : 'btn-pri'}
              disabled={busyId !== ''}
              onclick={() => void toggleClient(c.id, c.docked)}
            >
              {c.docked ? 'Disconnect' : 'Connect'}
            </button>
          {:else if c.note}
            <button type="button" class="btn-ghost" onclick={() => void copy(c.note!, 'CLI command')}>Copy CLI</button>
          {/if}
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
        <span class="mut sm">MCP HTTP config</span>
        <button type="button" class="link-btn" onclick={() => void copy(mcpSnippet, 'MCP config')}>Copy</button>
      </div>
      <pre class="code mono">{mcpSnippet}</pre>

      <div class="cb-head">
        <span class="mut sm">OpenAI / Anthropic proxy</span>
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
    gap: 0.1rem;
    min-width: 0;
  }
  .rm strong {
    font-size: var(--text-body);
    font-weight: 600;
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
