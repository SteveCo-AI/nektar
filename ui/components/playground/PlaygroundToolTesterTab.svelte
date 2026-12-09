<script lang="ts">
  import { fade, slide } from 'svelte/transition'
  import type { DockHookRunResult } from '../../lib/types'
  import { mcpJsonRpc, postJSON } from '../../lib/api'
  import { accordionSlide, crispFade } from '../../lib/motion'
  import { buildMcpToolPresets } from '../../lib/playground'

  interface Props {
    availableTools: Array<{ name: string; description?: string }>
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let { availableTools, onRefresh, onToast }: Props = $props()

  const presets = $derived(buildMcpToolPresets(availableTools.map((t) => t.name)))

  let selectedTool = $state('recall')
  let argsText = $state('{\n  "query": "refund policy",\n  "limit": 5\n}')
  let toolBusy = $state(false)
  let toolDurationMs = $state(0)
  let toolOk = $state<boolean | null>(null)
  let toolResponseText = $state('')

  let hookClient = $state<'claude' | 'codex' | 'cursor' | 'gemini'>('cursor')
  let hookName = $state<'prefetch' | 'session-start' | 'verify-receipt'>('prefetch')
  let hookPrompt = $state('What is our refund policy?')
  let hookBusy = $state(false)
  let hookResult = $state<DockHookRunResult | null>(null)
  let copiedJson = $state(false)

  function copyToolResponse() {
    void navigator.clipboard.writeText(toolResponseText).catch(() => {})
    copiedJson = true
    onToast('JSON-RPC response copied')
    setTimeout(() => {
      copiedJson = false
    }, 1500)
  }

  function applyPreset(tool: string, args: Record<string, unknown>) {
    selectedTool = tool
    argsText = JSON.stringify(args, null, 2)
  }

  async function runToolCall() {
    if (toolBusy) return
    let parsedArgs: Record<string, unknown> = {}
    try {
      const parsed = JSON.parse(argsText.trim() || '{}') as unknown
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        parsedArgs = parsed as Record<string, unknown>
      } else {
        onToast('Arguments must be a JSON object', true)
        return
      }
    } catch (err) {
      onToast(err instanceof Error ? `Invalid JSON: ${err.message}` : 'Invalid JSON arguments', true)
      return
    }

    toolBusy = true
    const t0 = performance.now()
    try {
      const rpc = await mcpJsonRpc<unknown>(
        'tools/call',
        { name: selectedTool, arguments: parsedArgs },
        `tool-${Date.now()}`
      )
      toolDurationMs = Math.max(1, Math.round(performance.now() - t0))
      toolOk = Boolean(rpc.ok && !rpc.data.error)
      toolResponseText = JSON.stringify(rpc.data, null, 2)
      if (!toolOk) {
        onToast(rpc.data.error?.message ?? `MCP error (${rpc.status})`, true)
      } else if (selectedTool === 'remember' || selectedTool === 'memory') {
        await onRefresh()
      }
    } finally {
      toolBusy = false
    }
  }

  async function runHookDryRun() {
    if (hookBusy) return
    hookBusy = true
    try {
      const r = await postJSON<{ ok?: boolean; hookResult?: DockHookRunResult; error?: string }>('/v1/dock/verify', {
        client: hookClient,
        runHook: hookName,
        hookPrompt: hookPrompt.trim(),
        hookOnly: true
      })
      if (!r.ok || r.data.error || !r.data.hookResult) {
        onToast(r.data.error ?? `Hook dry-run failed (${r.status})`, true)
        return
      }
      hookResult = r.data.hookResult
      onToast(hookResult.ok ? hookResult.detail : `Hook failed: ${hookResult.detail}`, !hookResult.ok)
    } finally {
      hookBusy = false
    }
  }
</script>

<div class="harness-grid">
  <!-- Left: Direct MCP JSON-RPC Tool Caller -->
  <section class="h-card" aria-label="Direct MCP JSON-RPC Tool Caller">
    {#if toolBusy}
      <div class="run-bar" aria-hidden="true"></div>
    {/if}
    <header class="hc-head">
      <div>
        <strong>MCP JSON-RPC Tool Caller</strong>
        <span class="mut xs mono">POST /mcp · tools/call</span>
      </div>
      {#if toolBusy}
        <span class="shimmer-lbl mono xs">Calling /mcp…</span>
      {:else if toolOk !== null}
        <span class="mono xs status-pill" class:ok={toolOk} class:err={!toolOk} in:fade={crispFade(150)}>
          {toolOk ? `OK · ${toolDurationMs}ms` : `ERR · ${toolDurationMs}ms`}
        </span>
      {/if}
    </header>

    <div class="hc-body">
      <div class="preset-row">
        {#each presets as p (p.label)}
          <button
            type="button"
            class="preset-btn xs"
            class:on={selectedTool === p.tool}
            onclick={() => applyPreset(p.tool, p.args)}
          >
            {p.tool}
          </button>
        {/each}
      </div>

      <div class="field-row">
        <label class="xs mut mono" for="mcp-tool-select">Tool</label>
        <select id="mcp-tool-select" class="inp mono" bind:value={selectedTool}>
          {#each availableTools as t (t.name)}
            <option value={t.name}>{t.name}</option>
          {:else}
            <option value="recall">recall</option>
            <option value="remember">remember</option>
            <option value="groundedAnswer">groundedAnswer</option>
            <option value="verify">verify</option>
            <option value="memory">memory</option>
            <option value="node">node</option>
          {/each}
        </select>
      </div>

      <div class="field-col">
        <label class="xs mut mono" for="mcp-tool-args">Arguments (JSON)</label>
        <textarea id="mcp-tool-args" class="code-in mono" rows="6" bind:value={argsText}></textarea>
      </div>

      <div class="act-row">
        <button type="button" class="btn-pri" disabled={toolBusy} onclick={() => void runToolCall()}>
          {toolBusy ? 'Calling /mcp…' : 'Call tool'}
        </button>
        {#if toolResponseText}
          <button
            type="button"
            class="btn-ghost"
            class:copied={copiedJson}
            onclick={copyToolResponse}
          >
            {copiedJson ? 'Copied ✓' : 'Copy JSON'}
          </button>
        {/if}
      </div>

      {#if toolResponseText}
        <pre
          class="out-box mono xs"
          data-testid="tool-tester-output"
          transition:slide={accordionSlide(190)}
        >{toolResponseText}</pre>
      {/if}
    </div>
  </section>

  <!-- Right: Native Lifecycle Hook Dry-Run -->
  <section class="h-card" aria-label="Native Lifecycle Hook Dry-Run">
    {#if hookBusy}
      <div class="run-bar" aria-hidden="true"></div>
    {/if}
    <header class="hc-head">
      <div>
        <strong>Native Lifecycle Hook Dry-Run</strong>
        <span class="mut xs mono">Read-only · 1.5s timeout · 0 sats</span>
      </div>
      {#if hookBusy}
        <span class="shimmer-lbl mono xs">Running hook…</span>
      {:else if hookResult}
        <span class="mono xs status-pill" class:ok={hookResult.ok} class:err={!hookResult.ok} in:fade={crispFade(150)}>
          {hookResult.ok ? `PASS · ${hookResult.durationMs}ms` : `FAIL · exit ${hookResult.exitCode}`}
        </span>
      {/if}
    </header>

    <div class="hc-body">
      <p class="mut xs">
        Runs the real <code class="mono">nektar dock hook</code> binary with synthetic stdin JSON so you verify your IDE hook protocol before opening Claude Code, Codex, Cursor, or Gemini CLI.
      </p>

      <div class="two-col">
        <div class="field-col">
          <label class="xs mut mono" for="hook-client-sel">Client protocol</label>
          <select id="hook-client-sel" class="inp mono" bind:value={hookClient}>
            <option value="cursor">cursor (JSON continue:true)</option>
            <option value="claude">claude (Claude Code)</option>
            <option value="codex">codex (Codex CLI)</option>
            <option value="gemini">gemini (Gemini CLI)</option>
          </select>
        </div>
        <div class="field-col">
          <label class="xs mut mono" for="hook-name-sel">Hook event</label>
          <select id="hook-name-sel" class="inp mono" bind:value={hookName}>
            <option value="prefetch">prefetch</option>
            <option value="session-start">session-start</option>
            <option value="verify-receipt">verify-receipt</option>
          </select>
        </div>
      </div>

      <div class="field-col">
        <label class="xs mut mono" for="hook-prompt-in">Synthetic prompt stdin</label>
        <input id="hook-prompt-in" type="text" class="inp" bind:value={hookPrompt} />
      </div>

      <div class="act-row">
        <button type="button" class="btn-pri" disabled={hookBusy} onclick={() => void runHookDryRun()}>
          {hookBusy ? 'Running hook…' : 'Run hook dry-run'}
        </button>
      </div>

      {#if hookResult}
        <div
          class="hook-summary xs mono"
          data-testid="hook-tester-output"
          transition:slide={accordionSlide(190)}
        >
          <div>
            <strong>{hookResult.detail}</strong>
            {#if hookResult.validJson} · valid JSON{/if}
          </div>
          {#if hookResult.stdout}
            <span class="mut">stdout:</span>
            <pre class="out-box mono xs">{hookResult.stdout}</pre>
          {/if}
          {#if hookResult.stderr}
            <span class="amber">stderr:</span>
            <pre class="out-box mono xs">{hookResult.stderr}</pre>
          {/if}
        </div>
      {/if}
    </div>
  </section>
</div>

<style>
  .harness-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 1rem;
    align-items: start;
  }
  .h-card {
    position: relative;
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    overflow: hidden;
  }
  .run-bar {
    position: absolute;
    top: 0;
    left: 0;
    right: 0;
    height: 2px;
    overflow: hidden;
    background: var(--amber-soft);
    z-index: 2;
    pointer-events: none;
  }
  .run-bar::after {
    content: '';
    display: block;
    width: 38%;
    height: 100%;
    background: linear-gradient(90deg, transparent, var(--amber), transparent);
    animation: nektar-bar-sweep 1.2s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .shimmer-lbl {
    display: inline-block;
    background: linear-gradient(90deg, var(--mut) 0%, var(--ink) 48%, var(--mut) 92%);
    background-size: 200% 100%;
    -webkit-background-clip: text;
    background-clip: text;
    color: transparent;
    animation: nektar-shimmer 2s linear infinite;
  }
  .status-pill {
    font-weight: 600;
  }
  .hc-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.7rem 0.95rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .hc-head > div {
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 0.45rem;
  }
  .hc-body {
    padding: 0.85rem 0.95rem;
    display: flex;
    flex-direction: column;
    gap: 0.7rem;
  }
  .hc-body p {
    margin: 0;
    line-height: 1.45;
  }
  .preset-row {
    display: flex;
    flex-wrap: wrap;
    gap: 0.35rem;
  }
  .preset-btn {
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 5px;
    padding: 0.22rem 0.55rem;
    color: var(--ink2);
    cursor: pointer;
    font-family: var(--mono);
    transition: border-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .preset-btn:hover {
    border-color: var(--line2);
    color: var(--ink);
  }
  .preset-btn:active {
    transform: scale(0.96);
  }
  .preset-btn.on {
    border-color: var(--amber);
    color: var(--amber);
  }
  .field-row {
    display: flex;
    align-items: center;
    gap: 0.6rem;
  }
  .field-col {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
  }
  .two-col {
    display: grid;
    grid-template-columns: 1fr 1fr;
    gap: 0.65rem;
  }
  .inp,
  .code-in {
    background: var(--surf2);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.45rem 0.62rem;
    color: var(--ink);
    font-size: 12.5px;
    width: 100%;
    box-sizing: border-box;
    transition: border-color 140ms var(--ease);
  }
  .inp:focus,
  .code-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .code-in {
    resize: vertical;
    line-height: 1.45;
  }
  .act-row {
    display: flex;
    align-items: center;
    gap: 0.5rem;
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.44rem 0.88rem;
    font-size: 12.5px;
    font-weight: 600;
    cursor: pointer;
    transition: filter 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-pri:hover:not(:disabled) {
    filter: brightness(1.06);
  }
  .btn-pri:active:not(:disabled) {
    transform: scale(0.97);
  }
  .btn-pri:disabled {
    opacity: 0.5;
    cursor: default;
  }
  .btn-ghost {
    background: none;
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.4rem 0.72rem;
    font-size: 12px;
    color: var(--ink2);
    cursor: pointer;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .btn-ghost:hover {
    border-color: var(--ink2);
    color: var(--ink);
  }
  .btn-ghost:active {
    transform: scale(0.97);
  }
  .btn-ghost.copied {
    border-color: var(--ok-line);
    color: var(--ok);
  }
  .out-box {
    margin: 0;
    padding: 0.65rem 0.75rem;
    background: var(--code-bg);
    color: var(--code-ink);
    border: 1px solid var(--line);
    border-radius: 6px;
    max-height: 320px;
    overflow: auto;
    white-space: pre-wrap;
    word-break: break-word;
    line-height: 1.45;
  }
  .hook-summary {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
  }
  .err {
    color: var(--bad);
  }
  @media (max-width: 960px) {
    .harness-grid,
    .two-col {
      grid-template-columns: 1fr;
    }
  }
</style>
