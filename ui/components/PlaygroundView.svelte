<script lang="ts">
  import { onMount } from 'svelte'
  import type {
    CitedSource,
    DockClient,
    PlaygroundRecalledFragment,
    PlaygroundToolTrace,
    PlaygroundTurn,
    State,
    VerifiedSpan
  } from '../lib/types'
  import { mcpJsonRpc, operatorFetch, postJSON } from '../lib/api'
  import { firstLine, prettyMemoryName } from '../lib/format'
  import { isInternalToolRecord } from '../lib/graph'
  import type { ResolvedTheme } from '../lib/theme'
  import McpAppFrame from './McpAppFrame.svelte'

  interface Props {
    s: State
    dockedApps: DockClient[]
    marketEnabled: boolean
    theme: ResolvedTheme
    onOpenMemory: (shard: string, seq?: number) => void
    onInspectReceipt: (token: string) => void
    onOpenAppsSheet: () => void
    onRefreshDock: () => Promise<void>
    onAskMarket: (question: string) => Promise<void>
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    dockedApps,
    marketEnabled,
    theme,
    onOpenMemory,
    onInspectReceipt,
    onOpenAppsSheet,
    onRefreshDock,
    onAskMarket,
    onRefresh,
    onToast
  }: Props = $props()

  let mode = $state<'local' | 'live-llm'>('local')
  let scope = $state<'all' | 'mine' | 'bought'>('all')
  let selectedClientId = $state('')
  let showAllClients = $state(false)
  let connectingId = $state('')

  let questionInput = $state('')
  let asking = $state(false)
  let turns = $state<PlaygroundTurn[]>([])
  let activeTurnId = $state<string | null>(null)
  let chatScrollEl = $state<HTMLDivElement | null>(null)

  // Discovered SEP-1865 MCP server capabilities
  let mcpToolCount = $state(5)
  let mcpAppResourceUri = $state('ui://nektar/grounded-answer')
  let mcpReady = $state(false)

  onMount(() => {
    void (async () => {
      try {
        const initRes = await mcpJsonRpc<{ capabilities?: { extensions?: Record<string, unknown> } }>(
          'initialize',
          {
            protocolVersion: '2025-06-18',
            capabilities: {},
            clientInfo: { name: 'nektar-playground', version: '0.1.0' }
          },
          'pg-init'
        )
        const listRes = await mcpJsonRpc<{
          tools?: Array<{ name: string; _meta?: { ui?: { resourceUri?: string } } }>
        }>('tools/list', {}, 'pg-tools')
        const tools = listRes.data?.result?.tools ?? []
        if (tools.length > 0) mcpToolCount = tools.length
        const gaTool = tools.find((t) => t.name === 'groundedAnswer')
        if (gaTool?._meta?.ui?.resourceUri) mcpAppResourceUri = gaTool._meta.ui.resourceUri
        mcpReady = Boolean(initRes.ok && listRes.ok)
      } catch {
        mcpReady = false
      }
    })()
  })

  // Sort AI clients: docked first, then detected, then rest
  const sortedClients = $derived.by<DockClient[]>(() => {
    return [...dockedApps].sort((a, b) => {
      if (a.docked !== b.docked) return a.docked ? -1 : 1
      if (a.detected !== b.detected) return a.detected ? -1 : 1
      return a.label.localeCompare(b.label)
    })
  })

  const connectedClients = $derived(sortedClients.filter((c) => c.docked))
  const visibleClients = $derived(showAllClients ? sortedClients : sortedClients.slice(0, 6))

  // Keep a sensible default active client selected
  $effect(() => {
    if (sortedClients.length === 0) return
    if (!selectedClientId || !sortedClients.some((c) => c.id === selectedClientId)) {
      selectedClientId = (connectedClients[0] ?? sortedClients[0]).id
    }
  })

  const activeClient = $derived<DockClient | null>(
    sortedClients.find((c) => c.id === selectedClientId) ?? connectedClients[0] ?? sortedClients[0] ?? null
  )

  const boughtFacts = $derived((s.feed ?? []).filter((f) => !isInternalToolRecord(f) && f.origin === 'bought'))
  const mineFacts = $derived((s.feed ?? []).filter((f) => !isInternalToolRecord(f) && f.origin !== 'bought'))

  // Dynamic starter prompts from live memories (including newly bought ones)
  const starterPrompts = $derived.by<Array<{ label: string; prompt: string; tag?: 'bought' | 'mine' | 'test' }>>(() => {
    const out: Array<{ label: string; prompt: string; tag?: 'bought' | 'mine' | 'test' }> = []
    if (boughtFacts.length > 0) {
      const bf = boughtFacts[0]
      const title = bf.purchase?.offerTitle || prettyMemoryName(bf.shard)
      out.push({
        label: `Test bought: ${firstLine(title, 34)}`,
        prompt: `What does our memory say about ${firstLine(title, 56)}?`,
        tag: 'bought'
      })
    }
    const feed = (s.feed ?? []).filter((f) => !isInternalToolRecord(f))
    if (feed.some((f) => f.shard.includes('refund'))) {
      out.push({
        label: 'Refund approval policy',
        prompt: 'What is our refund policy for Customer #4821?',
        tag: 'mine'
      })
    }
    if (feed.some((f) => f.shard.includes('incident'))) {
      out.push({
        label: 'EU-West failover & PgBouncer',
        prompt: 'How should we drain PgBouncer before promoting the EU-West standby?',
        tag: 'mine'
      })
    }
    if (feed.some((f) => f.shard.includes('architecture'))) {
      out.push({
        label: 'Architecture & anchor cadence',
        prompt: 'How does Nektar handle local SQLite WAL and anchor batching?',
        tag: 'mine'
      })
    }
    out.push({
      label: 'Test honest ungrounded refusal',
      prompt: 'What is our Mars orbital telemetry retention cadence?',
      tag: 'test'
    })
    return out.slice(0, 4)
  })

  const inspectedTurn = $derived<PlaygroundTurn | null>(
    (activeTurnId ? turns.find((t) => t.id === activeTurnId) : null) ?? turns[turns.length - 1] ?? null
  )

  function appendProtocolTrace(turnId: string, step: PlaygroundToolTrace) {
    turns = turns.map((t) => {
      if (t.id !== turnId) return t
      const prev = t.toolTrace ?? []
      if (prev.some((x) => x.tool === step.tool && x.detail === step.detail)) return t
      return { ...t, toolTrace: [...prev, step] }
    })
  }

  async function toggleConnectClient(c: DockClient, e: MouseEvent) {
    e.stopPropagation()
    if (connectingId) return
    connectingId = c.id
    try {
      const uninstall = c.docked
      const r = await operatorFetch(
        'POST',
        '/v1/dock/apply',
        { client: c.id, uninstall },
        uninstall ? `Disconnect ${c.label}` : `Connect ${c.label}`
      )
      if (!r) return
      const j = (await r.json().catch(() => ({}))) as { error?: string }
      if (!r.ok || j.error) {
        onToast(j.error ?? 'Could not update AI app connection', true)
        return
      }
      await onRefreshDock()
      selectedClientId = c.id
      onToast(uninstall ? `Disconnected ${c.label}` : `Connected ${c.label}`)
    } finally {
      connectingId = ''
    }
  }

  async function submitQuestion(e?: Event, overrideQ?: string) {
    e?.preventDefault()
    const q = (overrideQ ?? questionInput).trim()
    if (!q || asking) return
    asking = true
    if (!overrideQ) questionInput = ''

    const clientId = activeClient?.id || 'local-recall'
    const clientLabel = activeClient?.label || 'Local MCP'
    const clientProtocol = activeClient?.tierLabel || `MCP · ${mcpToolCount} tools`
    const turnId = `turn-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`

    try {
      if (mode === 'local') {
        // Real SEP-1865 MCP JSON-RPC tools/call to /mcp
        const tCall = performance.now()
        type GroundedSC = {
          modelLabel?: string
          grounded?: boolean
          verdict?: string
          answer?: string
          receiptToken?: string
          verifyUrl?: string
          verifiedSpans?: VerifiedSpan[]
          sources?: CitedSource[]
          citationsChecked?: number
          citationsMined?: number
          truthNote?: string
          recalledFragments?: PlaygroundRecalledFragment[]
          toolTrace?: PlaygroundToolTrace[]
        }
        const rpc = await mcpJsonRpc<{
          structuredContent?: GroundedSC
          content?: Array<{ type?: string; text?: string }>
          _meta?: { ui?: { resourceUri?: string } }
        }>(
          'tools/call',
          {
            name: 'groundedAnswer',
            arguments: { question: q, scope }
          },
          turnId
        )
        const rpcMs = Math.max(1, Math.round(performance.now() - tCall))

        let sc: GroundedSC | undefined = rpc.data.result?.structuredContent
        if (!sc && Array.isArray(rpc.data.result?.content)) {
          const txt = rpc.data.result?.content.find((c) => c.type === 'text' && c.text)?.text
          if (txt && txt.trim().startsWith('{')) {
            try {
              sc = JSON.parse(txt) as GroundedSC
            } catch {}
          }
        }

        if (!rpc.ok || rpc.data.error || !sc) {
          const errMsg = rpc.data.error?.message ?? `MCP call failed (${rpc.status})`
          const errTurn: PlaygroundTurn = {
            id: turnId,
            question: q,
            createdAt: Date.now(),
            clientId,
            clientLabel,
            clientProtocol,
            mode: 'local',
            modelLabel: 'Nektar Local Recall',
            scope,
            mcpApp: {
              resourceUri: mcpAppResourceUri,
              mimeType: 'text/html;profile=mcp-app',
              toolName: 'groundedAnswer'
            },
            grounded: false,
            verdict: 'red',
            answer: errMsg,
            error: errMsg,
            truthNote: 'Proofs confirm recorded and unaltered — never objective truth.',
            recalledFragments: [],
            toolTrace: [{ tool: 'mcp tools/call', ms: rpcMs, detail: errMsg }]
          }
          turns = [...turns, errTurn]
          activeTurnId = turnId
          onToast(errMsg, true)
          return
        }

        const resourceUri = mcpAppResourceUri
        const baseTrace = sc.toolTrace ?? []
        const turn: PlaygroundTurn = {
          id: turnId,
          question: q,
          createdAt: Date.now(),
          clientId,
          clientLabel,
          clientProtocol,
          mode: 'local',
          modelLabel: sc.modelLabel ?? 'Nektar Local Recall',
          scope,
          mcpApp: {
            resourceUri,
            mimeType: 'text/html;profile=mcp-app',
            toolName: 'groundedAnswer'
          },
          grounded: Boolean(sc.grounded),
          verdict: sc.verdict ?? (sc.grounded ? 'green' : 'ungrounded'),
          answer: sc.answer ?? '',
          receiptToken: sc.receiptToken,
          verifyUrl: sc.verifyUrl,
          verifiedSpans: sc.verifiedSpans ?? [],
          sources: sc.sources ?? [],
          citationsChecked: sc.citationsChecked,
          citationsMined: sc.citationsMined,
          truthNote: sc.truthNote,
          recalledFragments: sc.recalledFragments ?? [],
          toolTrace: [
            { tool: 'mcp tools/call', ms: rpcMs, detail: `POST /mcp groundedAnswer (scope: ${scope})` },
            ...baseTrace
          ]
        }
        turns = [...turns, turn]
        activeTurnId = turnId
        if (turn.grounded) await onRefresh()
        requestAnimationFrame(() => {
          if (chatScrollEl) chatScrollEl.scrollTop = chatScrollEl.scrollHeight
        })
        return
      }

      // Live LLM mode (server-side Gemini grounded + SEP-1865 MCP App presentation)
      const r = await postJSON<{
        ok?: boolean
        mode?: 'local' | 'live-llm'
        modelLabel?: string
        mcpApp?: { resourceUri: string; mimeType: string; toolName: string }
        grounded?: boolean
        verdict?: string
        answer?: string
        receiptToken?: string
        verifyUrl?: string
        verifiedSpans?: VerifiedSpan[]
        sources?: CitedSource[]
        citationsChecked?: number
        citationsMined?: number
        truthNote?: string
        recalledFragments?: PlaygroundRecalledFragment[]
        toolTrace?: PlaygroundToolTrace[]
        error?: string
      }>('/v1/playground/ask', {
        question: q,
        mode,
        scope,
        clientLabel
      })

      if (!r.ok || r.data.error) {
        const errMsg = r.data.error ?? `Request failed (${r.status})`
        const errTurn: PlaygroundTurn = {
          id: turnId,
          question: q,
          createdAt: Date.now(),
          clientId,
          clientLabel,
          clientProtocol,
          mode,
          modelLabel: 'gemini-4-hydrogen',
          scope,
          mcpApp: {
            resourceUri: mcpAppResourceUri,
            mimeType: 'text/html;profile=mcp-app',
            toolName: 'groundedAnswer'
          },
          grounded: false,
          verdict: 'red',
          answer: errMsg,
          error: errMsg,
          truthNote: 'Proofs confirm recorded and unaltered — never objective truth.',
          recalledFragments: [],
          toolTrace: []
        }
        turns = [...turns, errTurn]
        activeTurnId = turnId
        onToast(errMsg, true)
        return
      }

      const turn: PlaygroundTurn = {
        id: turnId,
        question: q,
        createdAt: Date.now(),
        clientId,
        clientLabel,
        clientProtocol,
        mode: r.data.mode ?? mode,
        modelLabel: r.data.modelLabel ?? 'gemini-4-hydrogen',
        scope,
        mcpApp: r.data.mcpApp ?? {
          resourceUri: mcpAppResourceUri,
          mimeType: 'text/html;profile=mcp-app',
          toolName: 'groundedAnswer'
        },
        grounded: Boolean(r.data.grounded),
        verdict: r.data.verdict ?? (r.data.grounded ? 'green' : 'ungrounded'),
        answer: r.data.answer ?? '',
        receiptToken: r.data.receiptToken,
        verifyUrl: r.data.verifyUrl,
        verifiedSpans: r.data.verifiedSpans ?? [],
        sources: r.data.sources ?? [],
        citationsChecked: r.data.citationsChecked,
        citationsMined: r.data.citationsMined,
        truthNote: r.data.truthNote,
        recalledFragments: r.data.recalledFragments ?? [],
        toolTrace: r.data.toolTrace ?? []
      }
      turns = [...turns, turn]
      activeTurnId = turnId
      if (turn.grounded) {
        await onRefresh()
      }
      requestAnimationFrame(() => {
        if (chatScrollEl) chatScrollEl.scrollTop = chatScrollEl.scrollHeight
      })
    } finally {
      asking = false
    }
  }

  async function rememberFromMcpApp(text: string, retestQuestion: string) {
    const clean = text.trim()
    if (!clean) return
    const r = await mcpJsonRpc<{ structuredContent?: { ok?: boolean } }>(
      'tools/call',
      {
        name: 'remember',
        arguments: { memory: 'default', text: clean }
      },
      `rem-${Date.now()}`
    )
    if (!r.ok || r.data.error) {
      onToast(r.data.error?.message ?? 'Could not save memory', true)
      return
    }
    onToast('Saved via MCP remember — re-testing your question…')
    await onRefresh()
    if (retestQuestion.trim()) {
      await submitQuestion(undefined, retestQuestion)
    }
  }

  async function copyReceipt(tok?: string) {
    if (!tok) return
    await navigator.clipboard.writeText(`receipt: ${tok}`).catch(() => {})
    onToast('Receipt copied')
  }
</script>

<div class="pg-shell">
  <!-- Left Workbench Rail: Connected AI Clients + Live Recall Trace -->
  <aside class="pg-rail" aria-label="Connected AI apps and recall trace">
    <!-- 1. Connected AI Clients List -->
    <section class="rail-card" aria-label="Connected AI UI clients">
      <div class="rc-head">
        <div class="rc-title">
          <span class="kicker">CONNECTED AI APPS</span>
          <span class="mut xs mono num">{connectedClients.length} hooked</span>
        </div>
        <button type="button" class="link-act amber" onclick={onOpenAppsSheet}>
          Manage →
        </button>
      </div>

      <div class="client-list" role="listbox" aria-label="Select AI client to test in Playground">
        {#each visibleClients as c (c.id)}
          {@const selected = activeClient?.id === c.id}
          <div
            class="client-row"
            class:selected
            role="option"
            aria-selected={selected}
            tabindex="0"
            onclick={() => (selectedClientId = c.id)}
            onkeydown={(e) => {
              if (e.key === 'Enter' || e.key === ' ') {
                e.preventDefault()
                selectedClientId = c.id
              }
            }}
          >
            <span class="c-dot" class:on={c.docked} aria-hidden="true"></span>
            <div class="c-info">
              <div class="c-name">{c.label}</div>
              <div class="c-sub xs mut mono">
                <span>{c.tierLabel}</span>
                {#if c.docked}
                  <span class="ok">· Hooked</span>
                {:else if c.detected}
                  <span>· Ready</span>
                {:else}
                  <span>· Manual</span>
                {/if}
              </div>
            </div>
            {#if !c.docked && c.oneClick}
              <button
                type="button"
                class="c-hook-btn"
                disabled={connectingId !== ''}
                onclick={(e) => void toggleConnectClient(c, e)}
              >
                {connectingId === c.id ? '…' : 'Connect'}
              </button>
            {:else if selected}
              <span class="c-active-mark xs mono amber">Using</span>
            {/if}
          </div>
        {:else}
          <div class="empty-rail xs mut">
            No AI apps detected yet. Open Manage to copy MCP or proxy config.
          </div>
        {/each}
      </div>

      {#if sortedClients.length > 6}
        <button type="button" class="rail-more xs mut" onclick={() => (showAllClients = !showAllClients)}>
          {showAllClients ? 'Show fewer apps ▴' : `Show all ${sortedClients.length} apps ▾`}
        </button>
      {/if}
    </section>

    <!-- 2. MCP & Recall Trace Inspector -->
    <section class="rail-card trace-card" aria-label="MCP and memory recall trace">
      <div class="rc-head">
        <div class="rc-title">
          <span class="kicker">MCP &amp; RECALL TRACE</span>
          {#if inspectedTurn}
            <span class="mut xs mono">
              {inspectedTurn.grounded ? `${inspectedTurn.recalledFragments?.length ?? 0} cited` : '0 matched'}
            </span>
          {/if}
        </div>
        {#if inspectedTurn?.receiptToken}
          <button
            type="button"
            class="link-act"
            onclick={() => onInspectReceipt(inspectedTurn.receiptToken!)}
          >
            Verify →
          </button>
        {/if}
      </div>

      {#if !inspectedTurn}
        <div class="empty-rail xs mut">
          Ask a question on the right to watch your hooked AI invoke <span class="mono">POST /mcp</span>
          (<span class="mono">recall</span> → <span class="mono">groundedAnswer</span>) and mount the
          <span class="mono">SEP-1865</span> app <span class="mono">{mcpAppResourceUri}</span>.
        </div>
      {:else}
        {#if inspectedTurn.toolTrace && inspectedTurn.toolTrace.length > 0}
          <div class="trace-steps">
            {#each inspectedTurn.toolTrace as step, idx (idx)}
              <div class="ts-row">
                <span class="ts-tool mono">{step.tool}</span>
                <span class="ts-ms mono num mut">{step.ms}ms</span>
                <span class="ts-det xs mut">{step.detail}</span>
              </div>
            {/each}
          </div>
        {/if}

        <div class="recalled-list">
          {#each inspectedTurn.recalledFragments ?? [] as frag (`${frag.shard}#${frag.seq}`)}
            <button
              type="button"
              class="rec-item"
              onclick={() => onOpenMemory(frag.shard, frag.seq)}
            >
              <div class="ri-top">
                <strong class="ri-name">{prettyMemoryName(frag.shard)}</strong>
                <span class="mono xs mut">#{frag.seq}{frag.rev ? ` · v${frag.rev}` : ''}</span>
              </div>
              <div class="ri-meta xs">
                {#if frag.origin === 'bought'}
                  <span class="ok">Bought{frag.purchase?.sellerHandle ? ` · ${frag.purchase.sellerHandle}` : ''}</span>
                {:else}
                  <span class="mut">Mine</span>
                {/if}
                <span class="mut">·</span>
                <span class:ok={frag.settled} class:amber={!frag.settled}>
                  {frag.settled ? 'Sealed' : 'Draft'}
                </span>
              </div>
              <p class="ri-snip">{firstLine(frag.text, 92)}</p>
            </button>
          {:else}
            <div class="empty-rail xs mut">
              No memory fragments matched in scope <strong class="mono">{inspectedTurn.scope}</strong>.
            </div>
          {/each}
        </div>
      {/if}
    </section>
  </aside>

  <!-- Main Chat Workbench -->
  <section class="pg-main" aria-label="Local AI Playground">
    <!-- Control Strip -->
    <header class="pg-bar">
      <div class="pg-target">
        <span class="c-dot" class:on={Boolean(activeClient?.docked)} aria-hidden="true"></span>
        <span class="mut sm">Using</span>
        <strong class="target-name">{activeClient?.label ?? 'Local MCP'}</strong>
        <span class="mut xs mono" title="Active /mcp memory profile: remember, recall, groundedAnswer, verify, memory">
          · {activeClient?.tierLabel ?? `MCP · ${mcpToolCount} tools`} · /mcp (remember · recall · groundedAnswer · verify · memory) · SEP-1865 {mcpReady ? 'ready' : 'host'}
        </span>
        {#if activeClient && !activeClient.docked && activeClient.oneClick}
          <button
            type="button"
            class="inline-connect"
            disabled={connectingId !== ''}
            onclick={(e) => void toggleConnectClient(activeClient, e)}
          >
            Connect now
          </button>
        {/if}
      </div>

      <div class="pg-controls">
        <div class="seg" role="group" aria-label="Answer generation engine">
          <button
            type="button"
            class:on={mode === 'local'}
            aria-pressed={mode === 'local'}
            onclick={() => (mode = 'local')}
          >
            Local Recall
          </button>
          <button
            type="button"
            class:on={mode === 'live-llm'}
            aria-pressed={mode === 'live-llm'}
            onclick={() => (mode = 'live-llm')}
          >
            Live LLM
          </button>
        </div>

        <div class="seg" role="group" aria-label="Memory search scope">
          <button type="button" class:on={scope === 'all'} aria-pressed={scope === 'all'} onclick={() => (scope = 'all')}>
            All
          </button>
          <button type="button" class:on={scope === 'mine'} aria-pressed={scope === 'mine'} onclick={() => (scope = 'mine')}>
            Mine ({mineFacts.length})
          </button>
          <button type="button" class:on={scope === 'bought'} aria-pressed={scope === 'bought'} onclick={() => (scope = 'bought')}>
            Bought ({boughtFacts.length})
          </button>
        </div>

        {#if turns.length > 0}
          <button
            type="button"
            class="link-act"
            onclick={() => {
              turns = []
              activeTurnId = null
            }}
          >
            Clear
          </button>
        {/if}
      </div>
    </header>

    <!-- Chat Conversation Stream -->
    <div class="pg-stream" bind:this={chatScrollEl}>
      {#if turns.length === 0}
        <div class="pg-empty">
          <div class="pe-head">
            <h2>Test how your AI recalls &amp; proves memories</h2>
            <p class="mut">
              Every answer executes an MCP <span class="mono">tools/call</span> (<span class="mono">recall</span> → <span class="mono">groundedAnswer</span>)
              and renders inside a sandboxed <span class="mono">SEP-1865</span> MCP App (<span class="mono">{mcpAppResourceUri}</span>).
              Hover any underlined phrase to inspect the exact memory — including items bought from the Market.
            </p>
          </div>

          <div class="starter-grid" role="list" aria-label="Suggested test prompts">
            {#each starterPrompts as sp (sp.prompt)}
              <button
                type="button"
                class="starter-card"
                disabled={asking}
                onclick={() => void submitQuestion(undefined, sp.prompt)}
              >
                <div class="sc-top">
                  <span class="sc-lbl">{sp.label}</span>
                  {#if sp.tag === 'bought'}
                    <span class="xs ok mono">Bought</span>
                  {:else if sp.tag === 'test'}
                    <span class="xs amber mono">Refusal check</span>
                  {/if}
                </div>
                <span class="sc-q mut sm">{sp.prompt}</span>
              </button>
            {/each}
          </div>
        </div>
      {:else}
        <div class="turns">
          {#each turns as turn (turn.id)}
            {@const isFocused = inspectedTurn?.id === turn.id}

            <div class="turn-pair">
              <!-- User Prompt -->
              <div class="user-msg">
                <div class="um-bubble">
                  <p>{turn.question}</p>
                  <span class="um-meta xs mut mono">
                    to {turn.clientLabel} · scope: {turn.scope}
                  </span>
                </div>
              </div>

              <!-- Sandboxed SEP-1865 MCP App Host Frame (ui://nektar/grounded-answer) -->
              <McpAppFrame
                resourceUri={turn.mcpApp?.resourceUri || mcpAppResourceUri}
                {turn}
                {marketEnabled}
                {theme}
                focused={isFocused}
                onFocus={() => (activeTurnId = turn.id)}
                {onOpenMemory}
                {onInspectReceipt}
                onRememberFact={rememberFromMcpApp}
                {onAskMarket}
                onCopyReceipt={(tok) => void copyReceipt(tok)}
                onProtocolEvent={appendProtocolTrace}
              />
            </div>
          {/each}
        </div>
      {/if}
    </div>

    <!-- Bottom Chat Composer -->
    <form class="pg-composer" onsubmit={(e) => void submitQuestion(e)}>
      <label class="sr-only" for="pg-question">Ask your hooked AI to test memory grounding</label>
      <input
        id="pg-question"
        type="text"
        class="pg-in"
        bind:value={questionInput}
        placeholder={`Ask ${activeClient?.label ?? 'your hooked AI'} to test memory grounding…`}
        disabled={asking}
      />
      <button type="submit" class="btn-pri" disabled={asking || !questionInput.trim()}>
        {asking ? 'Testing…' : 'Test memory'}
      </button>
    </form>
  </section>
</div>

<style>
  .sr-only {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip: rect(0 0 0 0);
    white-space: nowrap;
  }

  .pg-shell {
    max-width: 1260px;
    margin: 0 auto;
    padding: 1.15rem 1.4rem 2.2rem;
    display: grid;
    grid-template-columns: 296px minmax(0, 1fr);
    gap: 1rem;
    align-items: start;
  }

  /* Left Rail */
  .pg-rail {
    display: flex;
    flex-direction: column;
    gap: 0.9rem;
    min-width: 0;
  }
  .rail-card {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }
  .rc-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.65rem 0.85rem;
    border-bottom: 1px solid var(--line);
  }
  .rc-title {
    display: flex;
    align-items: baseline;
    gap: 0.45rem;
  }
  .kicker {
    font-size: 10.5px;
    font-weight: 700;
    letter-spacing: 0.06em;
    color: var(--mut);
  }
  .link-act {
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
  }
  .link-act:hover {
    color: var(--ink);
  }
  .link-act.amber {
    color: var(--amber);
  }

  /* Connected AI Clients List */
  .client-list {
    display: flex;
    flex-direction: column;
    padding: 0.35rem;
    gap: 2px;
  }
  .client-row {
    display: grid;
    grid-template-columns: 10px minmax(0, 1fr) auto;
    align-items: center;
    gap: 0.55rem;
    padding: 0.48rem 0.55rem;
    border-radius: 7px;
    border: 1px solid transparent;
    cursor: pointer;
    transition: background-color 130ms var(--ease), border-color 130ms var(--ease);
  }
  .client-row:hover {
    background: var(--bg-deep);
  }
  .client-row.selected {
    background: var(--bg-deep);
    border-color: var(--line2);
  }
  .c-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    border: 1.5px solid var(--mut2);
    background: transparent;
    flex-shrink: 0;
  }
  .c-dot.on {
    border-color: var(--ok);
    background: var(--ok);
  }
  .c-info {
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 0.06rem;
  }
  .c-name {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .c-sub {
    display: flex;
    align-items: center;
    gap: 0.25rem;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .c-hook-btn {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 5px;
    color: var(--ink2);
    font-size: 11px;
    font-weight: 500;
    padding: 0.16rem 0.45rem;
    cursor: pointer;
  }
  .c-hook-btn:hover {
    border-color: var(--amber);
    color: var(--amber);
  }
  .c-active-mark {
    font-weight: 600;
  }
  .rail-more {
    background: transparent;
    border: 0;
    border-top: 1px solid var(--line);
    padding: 0.45rem 0.85rem;
    text-align: left;
    cursor: pointer;
  }
  .rail-more:hover {
    color: var(--ink);
  }

  /* Recall Trace Card */
  .trace-steps {
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
    padding: 0.6rem 0.85rem;
    background: var(--bg-deep);
    border-bottom: 1px solid var(--line);
  }
  .ts-row {
    display: grid;
    grid-template-columns: auto auto;
    gap: 0.1rem 0.5rem;
    align-items: baseline;
  }
  .ts-tool {
    font-size: 12px;
    font-weight: 600;
    color: var(--amber);
  }
  .ts-ms {
    justify-self: end;
    font-size: 11px;
  }
  .ts-det {
    grid-column: 1 / -1;
    line-height: 1.35;
  }
  .recalled-list {
    display: flex;
    flex-direction: column;
    padding: 0.4rem;
    gap: 0.25rem;
    max-height: 330px;
    overflow-y: auto;
  }
  .rec-item {
    width: 100%;
    text-align: left;
    background: transparent;
    border: 1px solid transparent;
    border-radius: 7px;
    padding: 0.5rem 0.55rem;
    color: inherit;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
    transition: background-color 130ms var(--ease), border-color 130ms var(--ease);
  }
  .rec-item:hover {
    background: var(--bg-deep);
    border-color: var(--line2);
  }
  .ri-top {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.35rem;
  }
  .ri-name {
    font-size: 12.5px;
    color: var(--ink);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .ri-meta {
    display: flex;
    align-items: center;
    gap: 0.3rem;
    flex-wrap: wrap;
  }
  .ri-snip {
    margin: 0;
    font-size: 12px;
    color: var(--mut);
    line-height: 1.4;
  }
  .empty-rail {
    padding: 0.9rem 0.85rem;
    line-height: 1.5;
  }

  /* Main Chat Workbench */
  .pg-main {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    min-height: calc(100vh - 112px);
    min-width: 0;
  }

  .pg-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.75rem;
    flex-wrap: wrap;
    padding: 0.68rem 1rem;
    border-bottom: 1px solid var(--line);
  }
  .pg-target {
    display: flex;
    align-items: center;
    gap: 0.42rem;
    flex-wrap: wrap;
    min-width: 0;
  }
  .target-name {
    font-size: 14px;
    font-weight: 600;
    color: var(--ink);
  }
  .inline-connect {
    margin-left: 0.2rem;
    background: var(--amber-soft);
    border: 1px solid var(--amber-line);
    border-radius: 6px;
    color: var(--amber);
    font-size: 11.5px;
    font-weight: 600;
    padding: 0.16rem 0.5rem;
    cursor: pointer;
  }

  .pg-controls {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    flex-wrap: wrap;
  }
  .seg {
    display: inline-flex;
    background: var(--bg-deep);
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
    padding: 0.22rem 0.52rem;
    font-size: 12px;
    font-weight: 500;
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 130ms var(--ease), color 130ms var(--ease);
  }
  .seg button.on {
    background: var(--surf2);
    color: var(--ink);
    font-weight: 600;
  }

  /* Chat Stream */
  .pg-stream {
    flex: 1;
    overflow-y: auto;
    padding: 1.2rem 1.25rem;
    display: flex;
    flex-direction: column;
    gap: 1.25rem;
  }

  .pg-empty {
    margin: auto 0;
    max-width: 680px;
    align-self: center;
    width: 100%;
    display: flex;
    flex-direction: column;
    gap: 1.3rem;
    padding: 1.5rem 0;
  }
  .pe-head h2 {
    margin: 0 0 0.4rem;
    font-size: 20px;
    font-weight: 600;
    letter-spacing: -0.025em;
    color: var(--ink);
  }
  .pe-head p {
    margin: 0;
    font-size: var(--text-body);
    line-height: 1.55;
  }
  .starter-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.65rem;
  }
  .starter-card {
    text-align: left;
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 9px;
    padding: 0.78rem 0.9rem;
    color: var(--ink);
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
    transition: border-color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .starter-card:hover {
    border-color: var(--amber);
    background: var(--surf2);
  }
  .sc-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.4rem;
  }
  .sc-lbl {
    font-size: 13px;
    font-weight: 600;
    color: var(--ink);
  }
  .sc-q {
    line-height: 1.4;
  }

  /* Conversation Turns */
  .turns {
    display: flex;
    flex-direction: column;
    gap: 1.25rem;
  }
  .turn-pair {
    display: flex;
    flex-direction: column;
    gap: 0.65rem;
  }
  .user-msg {
    display: flex;
    justify-content: flex-end;
  }
  .um-bubble {
    max-width: 78%;
    background: var(--bg-deep);
    border: 1px solid var(--line2);
    border-radius: 11px 11px 3px 11px;
    padding: 0.65rem 0.9rem;
    display: flex;
    flex-direction: column;
    gap: 0.25rem;
  }
  .um-bubble p {
    margin: 0;
    font-size: var(--text-body);
    color: var(--ink);
    line-height: 1.48;
  }
  .um-meta {
    text-align: right;
  }

  /* Bottom Composer */
  .pg-composer {
    display: flex;
    align-items: center;
    gap: 0.55rem;
    padding: 0.72rem 0.9rem;
    border-top: 1px solid var(--line);
    background: var(--bg-deep);
    border-radius: 0 0 var(--radius) var(--radius);
  }
  .pg-in {
    flex: 1;
    min-width: 0;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 8px;
    color: var(--ink);
    padding: 0.52rem 0.8rem;
    font-size: var(--text-body);
    outline: none;
  }
  .pg-in:focus {
    border-color: var(--amber);
  }
  .pg-in::placeholder {
    color: var(--mut2);
  }

  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 8px;
    padding: 0.5rem 0.95rem;
    font-size: var(--text-sm);
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
  }
  .btn-pri:disabled {
    opacity: 0.45;
    cursor: default;
  }

  .xs {
    font-size: 11.5px;
  }
  .sm {
    font-size: var(--text-sm);
  }
  .ok {
    color: var(--ok);
  }
  .amber {
    color: var(--amber);
  }
  .mut {
    color: var(--mut);
  }

  @media (max-width: 960px) {
    .pg-shell {
      grid-template-columns: 1fr;
      padding: 0.9rem 0.9rem 2rem;
    }
    .pg-main {
      min-height: 540px;
    }
    .starter-grid {
      grid-template-columns: 1fr;
    }
  }
</style>
