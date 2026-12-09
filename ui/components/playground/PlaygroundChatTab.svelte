<script lang="ts">
  import { fade, fly } from 'svelte/transition'
  import type {
    PlaygroundToolTrace,
    PlaygroundTurn,
    ProofMode,
    State
  } from '../../lib/types'
  import { downloadReceiptBundle, mcpJsonRpc, postJSON, proveReceiptBundle } from '../../lib/api'
  import { firstLine, prettyMemoryName } from '../../lib/format'
  import { isInternalToolRecord } from '../../lib/graph'
  import { crispFade, panelFly, prefersReducedMotion } from '../../lib/motion'
  import {
    buildCliMarkdownPreview,
    buildStarterPrompts,
    parseMcpGroundedResult,
    type DockRollupSummary
  } from '../../lib/playground'
  import { CLEARANCE_TIERS, clearanceTierForLevel } from '../../lib/trust'
  import type { ResolvedTheme } from '../../lib/theme'
  import McpAppFrame from '../McpAppFrame.svelte'

  interface Props {
    s: State
    dockSummary: DockRollupSummary
    scopedMemory?: string
    onClearScopedMemory?: () => void
    marketEnabled: boolean
    theme: ResolvedTheme
    mcpReady: boolean
    mcpToolCount: number
    mcpAppResourceUri: string
    onOpenMemory: (shard: string, seq?: number, opts?: { receipt?: string; cite?: number }) => void
    onInspectReceipt: (token: string) => void
    onOpenDocksTab: () => void
    onAskMarket: (question: string) => Promise<void>
    onRefresh: () => Promise<void>
    onToast: (msg: string, isErr?: boolean) => void
  }

  let {
    s,
    dockSummary,
    scopedMemory = '',
    onClearScopedMemory,
    marketEnabled,
    theme,
    mcpReady,
    mcpToolCount,
    mcpAppResourceUri,
    onOpenMemory,
    onInspectReceipt,
    onOpenDocksTab,
    onAskMarket,
    onRefresh,
    onToast
  }: Props = $props()

  type RenderView = 'app' | 'cli' | 'json'

  let mode = $state<'local' | 'live-llm'>('local')
  let scope = $state<'all' | 'mine' | 'bought'>('all')
  let callerClearance = $state<number>(25)
  let allowUnanchored = $state<boolean>(false)
  let proofMode = $state<ProofMode>('exact')
  let pinnedSnapshot = $state<boolean>(true)
  let optionsOpen = $state<boolean>(false)
  let traceOpen = $state<boolean>(false)
  let showDerivationTree = $state<boolean>(false)
  let showProtocolLog = $state<boolean>(false)
  let questionInput = $state('')
  let asking = $state(false)
  let pendingQuestion = $state('')
  let seeding = $state(false)
  let proving = $state(false)
  let savingDerivedTurnId = $state<string | null>(null)
  let turns = $state<PlaygroundTurn[]>([])
  let activeTurnId = $state<string | null>(null)
  let renderViewByTurn = $state<Record<string, RenderView>>({})
  let chatScrollEl = $state<HTMLDivElement | null>(null)

  const cleanFeed = $derived((s.feed ?? []).filter((f) => !isInternalToolRecord(f)))
  const boughtFacts = $derived(cleanFeed.filter((f) => f.origin === 'bought'))
  const mineFacts = $derived(cleanFeed.filter((f) => f.origin !== 'bought'))
  const starterPrompts = $derived(buildStarterPrompts(s.feed))
  const activeClearanceTier = $derived(clearanceTierForLevel(callerClearance))

  const inspectedTurn = $derived<PlaygroundTurn | null>(
    (activeTurnId ? turns.find((t) => t.id === activeTurnId) : null) ?? turns[turns.length - 1] ?? null
  )

  function getRenderView(turnId: string): RenderView {
    return renderViewByTurn[turnId] ?? 'app'
  }

  function setRenderView(turnId: string, view: RenderView) {
    renderViewByTurn = { ...renderViewByTurn, [turnId]: view }
  }

  function appendProtocolTrace(turnId: string, step: PlaygroundToolTrace) {
    turns = turns.map((t) => {
      if (t.id !== turnId) return t
      const prev = t.toolTrace ?? []
      if (prev.some((x) => x.tool === step.tool && x.detail === step.detail)) return t
      return { ...t, toolTrace: [...prev, step] }
    })
    if (turns[turns.length - 1]?.id === turnId) {
      setTimeout(scrollBottom, 60)
    }
  }

  async function seedSampleFact() {
    if (seeding) return
    seeding = true
    try {
      const r = await mcpJsonRpc<{ structuredContent?: { ok?: boolean } }>(
        'tools/call',
        {
          name: 'remember',
          arguments: {
            memory: 'refund-policy',
            text: 'Customer #4821 approved for $500 refund under enterprise SLA policy v2.3.'
          }
        },
        `seed-${Date.now()}`
      )
      if (!r.ok || r.data.error) {
        onToast(r.data.error?.message ?? 'Could not seed sample fact', true)
        return
      }
      onToast('Saved sample fact in refund-policy')
      await onRefresh()
    } finally {
      seeding = false
    }
  }

  async function submitQuestion(e?: Event, overrideQ?: string) {
    e?.preventDefault()
    const q = (overrideQ ?? questionInput).trim()
    if (!q || asking) return
    asking = true
    pendingQuestion = q
    if (!overrideQ) questionInput = ''
    scrollBottom()

    const turnId = `turn-${Date.now()}-${Math.random().toString(36).slice(2, 6)}`
    const clientLabel = mode === 'local' ? 'Local /mcp Simulator' : 'Live LLM Simulator'
    const clientProtocol = `MCP · ${mcpToolCount} tools`
    const runClearance = callerClearance
    const runAllowUnanchored = allowUnanchored
    const runProofMode = proofMode
    const runPinnedSnapshot = pinnedSnapshot

    try {
      if (mode === 'local') {
        const tCall = performance.now()
        const rpcArgs: Record<string, unknown> = {
          question: q,
          scope,
          callerClearance: runClearance,
          allowUnanchored: runAllowUnanchored,
          proofMode: runProofMode,
          pinnedSnapshot: runPinnedSnapshot,
          ...(runProofMode === 'zk_private' ? { privateMode: true } : {})
        }
        if (scopedMemory) rpcArgs.memory = scopedMemory
        const rpc = await mcpJsonRpc<{
          structuredContent?: Record<string, unknown>
          content?: Array<{ type?: string; text?: string }>
        }>(
          'tools/call',
          {
            name: 'groundedAnswer',
            arguments: rpcArgs
          },
          turnId
        )
        const rpcMs = Math.max(1, Math.round(performance.now() - tCall))
        const sc = parseMcpGroundedResult(rpc.data.result as Parameters<typeof parseMcpGroundedResult>[0])

        if (!rpc.ok || rpc.data.error || !sc) {
          const errMsg = rpc.data.error?.message ?? `MCP call failed (${rpc.status})`
          const errTurn: PlaygroundTurn = {
            id: turnId,
            question: q,
            createdAt: Date.now(),
            clientId: 'local-mcp',
            clientLabel,
            clientProtocol,
            mode: 'local',
            modelLabel: 'Nektar Local Recall',
            scope,
            callerClearance: runClearance,
            allowUnanchored: runAllowUnanchored,
            mcpApp: { resourceUri: mcpAppResourceUri, mimeType: 'text/html;profile=mcp-app', toolName: 'groundedAnswer' },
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

        const turn: PlaygroundTurn = {
          id: turnId,
          question: q,
          createdAt: Date.now(),
          clientId: 'local-mcp',
          clientLabel,
          clientProtocol,
          mode: 'local',
          modelLabel: sc.modelLabel ?? 'Nektar Local Recall',
          scope,
          callerClearance: sc.callerClearance ?? runClearance,
          allowUnanchored: sc.allowUnanchored ?? runAllowUnanchored,
          hiddenByClearance: sc.hiddenByClearance ?? 0,
          blockedUnanchored: sc.blockedUnanchored ?? 0,
          proofMode: sc.proofMode ?? runProofMode,
          pinnedSnapshot: sc.pinnedSnapshot ?? runPinnedSnapshot,
          automatonSteps: sc.automatonSteps ?? [],
          derivationSteps: sc.derivationSteps ?? [],
          mcpApp: { resourceUri: mcpAppResourceUri, mimeType: 'text/html;profile=mcp-app', toolName: 'groundedAnswer' },
          grounded: Boolean(sc.grounded),
          verdict: sc.verdict ?? (sc.grounded ? 'green' : 'ungrounded'),
          answer: sc.answer ?? '',
          linkedAnswer: sc.linkedAnswer,
          refLinkedAnswer: sc.refLinkedAnswer,
          footer: sc.footer,
          receiptToken: sc.receiptToken,
          verifyUrl: sc.verifyUrl,
          verifiedSpans: sc.verifiedSpans ?? [],
          sources: sc.sources ?? [],
          citationsChecked: sc.citationsChecked,
          citationsMined: sc.citationsMined,
          truthNote: sc.truthNote,
          recalledFragments: sc.recalledFragments ?? [],
          toolTrace: [
            {
              tool: 'POST /mcp',
              ms: rpcMs,
              detail: `groundedAnswer (${runProofMode === 'zk_private' ? 'Private ZK' : clearanceTierForLevel(runClearance).label} · ${runAllowUnanchored ? '+ Drafts' : 'Sealed only'}${runPinnedSnapshot ? ' · Pinned' : ''})`
            },
            ...(sc.toolTrace ?? [])
          ]
        }
        turns = [...turns, turn]
        activeTurnId = turnId
        await onRefresh()
        scrollBottom()
        return
      }

      const r = await postJSON<{
        mode?: 'local' | 'live-llm'
        modelLabel?: string
        mcpApp?: { resourceUri: string; mimeType: string; toolName: string }
        grounded?: boolean
        verdict?: string
        answer?: string
        linkedAnswer?: string
        refLinkedAnswer?: string
        footer?: string
        receiptToken?: string
        verifyUrl?: string
        verifiedSpans?: PlaygroundTurn['verifiedSpans']
        sources?: PlaygroundTurn['sources']
        citationsChecked?: number
        citationsMined?: number
        truthNote?: string
        recalledFragments?: PlaygroundTurn['recalledFragments']
        toolTrace?: PlaygroundTurn['toolTrace']
        callerClearance?: number
        allowUnanchored?: boolean
        hiddenByClearance?: number
        blockedUnanchored?: number
        proofMode?: ProofMode
        pinnedSnapshot?: boolean
        automatonSteps?: PlaygroundTurn['automatonSteps']
        derivationSteps?: PlaygroundTurn['derivationSteps']
        error?: string
      }>('/v1/playground/ask', {
        question: q,
        mode,
        scope,
        notebook: scopedMemory || undefined,
        clientLabel,
        callerClearance: runClearance,
        allowUnanchored: runAllowUnanchored,
        proofMode: runProofMode,
        pinnedSnapshot: runPinnedSnapshot
      })

      if (!r.ok || r.data.error) {
        const errMsg = r.data.error ?? `Request failed (${r.status})`
        const errTurn: PlaygroundTurn = {
          id: turnId,
          question: q,
          createdAt: Date.now(),
          clientId: 'live-llm',
          clientLabel,
          clientProtocol,
          mode,
          modelLabel: 'Live LLM',
          scope,
          callerClearance: runClearance,
          allowUnanchored: runAllowUnanchored,
          mcpApp: { resourceUri: mcpAppResourceUri, mimeType: 'text/html;profile=mcp-app', toolName: 'groundedAnswer' },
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
        clientId: 'live-llm',
        clientLabel,
        clientProtocol,
        mode: r.data.mode ?? mode,
        modelLabel: r.data.modelLabel ?? 'Live LLM',
        scope,
        callerClearance: r.data.callerClearance ?? runClearance,
        allowUnanchored: r.data.allowUnanchored ?? runAllowUnanchored,
        hiddenByClearance: r.data.hiddenByClearance ?? 0,
        blockedUnanchored: r.data.blockedUnanchored ?? 0,
        proofMode: r.data.proofMode ?? runProofMode,
        pinnedSnapshot: r.data.pinnedSnapshot ?? runPinnedSnapshot,
        automatonSteps: r.data.automatonSteps ?? [],
        derivationSteps: r.data.derivationSteps ?? [],
        mcpApp: r.data.mcpApp ?? { resourceUri: mcpAppResourceUri, mimeType: 'text/html;profile=mcp-app', toolName: 'groundedAnswer' },
        grounded: Boolean(r.data.grounded),
        verdict: r.data.verdict ?? (r.data.grounded ? 'green' : 'ungrounded'),
        answer: r.data.answer ?? '',
        linkedAnswer: r.data.linkedAnswer,
        refLinkedAnswer: r.data.refLinkedAnswer,
        footer: r.data.footer,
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
      await onRefresh()
      scrollBottom()
    } finally {
      asking = false
      pendingQuestion = ''
    }
  }

  function scrollBottom() {
    requestAnimationFrame(() => {
      if (!chatScrollEl) return
      chatScrollEl.scrollTo({
        top: chatScrollEl.scrollHeight,
        behavior: prefersReducedMotion() ? 'auto' : 'smooth'
      })
    })
  }

  async function rememberFromMcpApp(text: string, retestQuestion: string) {
    const clean = text.trim()
    if (!clean) return
    const r = await mcpJsonRpc<{ structuredContent?: { ok?: boolean } }>(
      'tools/call',
      { name: 'remember', arguments: { memory: 'default', text: clean } },
      `rem-${Date.now()}`
    )
    if (!r.ok || r.data.error) {
      onToast(r.data.error?.message ?? 'Could not save memory', true)
      return
    }
    onToast('Saved via MCP remember — re-testing…')
    await onRefresh()
    if (retestQuestion.trim()) {
      await submitQuestion(undefined, retestQuestion)
    }
  }

  async function saveTurnAsDerivedKnowledge(turn: PlaygroundTurn) {
    if (!turn.receiptToken || savingDerivedTurnId) return
    savingDerivedTurnId = turn.id
    try {
      const r = await postJSON<{
        ok?: boolean
        shard?: string
        seq?: number
        error?: string
      }>('/v1/remember', { fromReceipt: turn.receiptToken })
      if (!r.ok || !r.data.shard || !r.data.seq) {
        onToast(r.data.error ?? 'Could not save derived memory', true)
        return
      }
      const derived = { shard: r.data.shard, seq: r.data.seq, aorgKind: 'derived' as const }
      turns = turns.map((t) => (t.id === turn.id ? { ...t, derivedVertex: derived } : t))
      onToast(`Saved derived memory → ${derived.shard}#${derived.seq}`)
      await onRefresh()
    } finally {
      savingDerivedTurnId = null
    }
  }

  async function retryWithGates(question: string, nextClearance?: number, nextAllowUnanchored?: boolean) {
    if (typeof nextClearance === 'number') callerClearance = nextClearance
    if (typeof nextAllowUnanchored === 'boolean') allowUnanchored = nextAllowUnanchored
    await submitQuestion(undefined, question)
  }

  async function copyText(txt: string, label: string) {
    await navigator.clipboard.writeText(txt).catch(() => {})
    onToast(`${label} copied`)
  }

  async function exportTurnReceipt(turn: PlaygroundTurn) {
    if (!turn.receiptToken || proving) return
    proving = true
    try {
      let res = await proveReceiptBundle({ token: turn.receiptToken })
      if (!res.ok && res.error?.toLowerCase().includes('allow-unanchored')) {
        res = await proveReceiptBundle({ token: turn.receiptToken, allowUnanchored: true })
      }
      if (!res.ok || !res.bundle) {
        onToast(res.error ?? 'Could not export .receipt.json', true)
        return
      }
      const fname = downloadReceiptBundle(res.bundle, 'playground-receipt')
      onToast(`Downloaded ${fname}`)
    } finally {
      proving = false
    }
  }
</script>

<div class="chat-layout" class:trace-open={traceOpen}>
  <!-- Main Grounded Chat Column -->
  <section class="chat-main" aria-label="Local MCP Grounding Simulator">
    <!-- Single Calm Top Bar -->
    <header class="chat-bar" data-testid="playground-preflight">
      <div class="cb-row">
        <div class="cb-left">
          <strong class="cb-title">Memory chat</strong>
          <span class="mut xs">
            {proofMode === 'zk_private' ? 'Private ZK' : activeClearanceTier.label}
            · {allowUnanchored ? 'Sealed + drafts' : 'Sealed only'}
            {#if mode === 'live-llm'}· Live LLM{/if}
            {#if scope !== 'all'}· {scope === 'mine' ? 'Mine' : 'Bought'}{/if}
          </span>
          {#if scopedMemory}
            <span class="mut xs" data-testid="playground-scoped-memory">
              · <strong class="amber">{prettyMemoryName(scopedMemory)}</strong>
              {#if onClearScopedMemory}
                <button type="button" class="mini-act" onclick={onClearScopedMemory} aria-label="Clear memory scope">×</button>
              {/if}
            </span>
          {/if}
        </div>

        <div class="cb-controls">
          {#if cleanFeed.length === 0}
            <button type="button" class="mini-act" disabled={seeding} onclick={() => void seedSampleFact()}>
              {seeding ? 'Seeding…' : 'Seed sample fact'}
            </button>
          {/if}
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
          <button
            type="button"
            class="bar-toggle"
            class:on={optionsOpen}
            aria-expanded={optionsOpen}
            data-testid="playground-options-toggle"
            onclick={() => (optionsOpen = !optionsOpen)}
          >
            Options {optionsOpen ? '▴' : '▾'}
          </button>
          <button
            type="button"
            class="bar-toggle"
            class:on={traceOpen}
            aria-expanded={traceOpen}
            data-testid="playground-trace-toggle"
            onclick={() => (traceOpen = !traceOpen)}
          >
            Trace{#if inspectedTurn} · {inspectedTurn.grounded ? `${inspectedTurn.recalledFragments?.length ?? 0} cited` : '0'}{/if} {traceOpen ? '◂' : '▸'}
          </button>
        </div>
      </div>

      {#if optionsOpen}
        <div class="cb-drawer" data-testid="playground-options-drawer">
          <div class="cb-drawer-row">
            <div class="gate-ctrl">
              <span class="gate-lbl xs mut">Mode</span>
              <div class="seg seg-sm" role="group" aria-label="Answer generation mode">
                <button type="button" class:on={mode === 'local'} aria-pressed={mode === 'local'} onclick={() => (mode = 'local')}>
                  Local Recall
                </button>
                <button type="button" class:on={mode === 'live-llm'} aria-pressed={mode === 'live-llm'} onclick={() => (mode = 'live-llm')}>
                  Live LLM
                </button>
              </div>
            </div>

            <div class="gate-ctrl">
              <span class="gate-lbl xs mut">Scope</span>
              <div class="seg seg-sm" role="group" aria-label="Memory scope">
                <button type="button" class:on={scope === 'all'} aria-pressed={scope === 'all'} onclick={() => (scope = 'all')}>
                  All ({cleanFeed.length})
                </button>
                <button type="button" class:on={scope === 'mine'} aria-pressed={scope === 'mine'} onclick={() => (scope = 'mine')}>
                  Mine ({mineFacts.length})
                </button>
                <button type="button" class:on={scope === 'bought'} aria-pressed={scope === 'bought'} onclick={() => (scope = 'bought')}>
                  Bought ({boughtFacts.length})
                </button>
              </div>
            </div>

            <button type="button" class="pf-link xs" onclick={onOpenDocksTab}>
              <span
                class="dot"
                class:ok={dockSummary.live > 0 && dockSummary.needsAttention === 0}
                class:warn={dockSummary.needsAttention > 0}
              ></span>
              AI Docks ({dockSummary.live} live) →
            </button>
          </div>

          <div class="cb-drawer-row">
            <div class="gate-ctrl">
              <span class="gate-lbl xs mut">Clearance</span>
              <div class="seg seg-sm" role="group" aria-label="Caller clearance tier" data-testid="playground-clearance-seg">
                {#each CLEARANCE_TIERS as tier (tier.id)}
                  <button
                    type="button"
                    class:on={activeClearanceTier.id === tier.id}
                    aria-pressed={activeClearanceTier.id === tier.id}
                    title={tier.description}
                    onclick={() => (callerClearance = tier.level)}
                  >
                    {tier.label}
                  </button>
                {/each}
              </div>
            </div>

            <div class="gate-ctrl">
              <span class="gate-lbl xs mut">SPV gate</span>
              <div class="seg seg-sm" role="group" aria-label="SPV unanchored gate" data-testid="playground-spv-seg">
                <button
                  type="button"
                  class:on={!allowUnanchored}
                  aria-pressed={!allowUnanchored}
                  title="Only on-chain sealed memories pass SPV-before-decrypt"
                  onclick={() => (allowUnanchored = false)}
                >
                  Sealed only
                </button>
                <button
                  type="button"
                  class:on={allowUnanchored}
                  aria-pressed={allowUnanchored}
                  title="Include unsealed local drafts in recall"
                  onclick={() => (allowUnanchored = true)}
                >
                  + Drafts
                </button>
              </div>
            </div>

            <div class="gate-ctrl">
              <span class="gate-lbl xs mut">Proof</span>
              <div class="seg seg-sm" role="group" aria-label="Proof generation mode" data-testid="playground-proofmode-seg">
                <button
                  type="button"
                  class:on={proofMode === 'exact'}
                  aria-pressed={proofMode === 'exact'}
                  title="Standard exact citation or formal derivation receipt"
                  onclick={() => (proofMode = 'exact')}
                >
                  Exact / Formal
                </button>
                <button
                  type="button"
                  class:on={proofMode === 'zk_private'}
                  aria-pressed={proofMode === 'zk_private'}
                  title="Private ZK receipt hiding caller clearance tier"
                  onclick={() => (proofMode = 'zk_private')}
                >
                  Private ZK
                </button>
              </div>
            </div>

            <label class="pin-chk xs" data-testid="playground-pin-toggle" title="Pin snapshot root & embedder for deterministic replay">
              <input type="checkbox" bind:checked={pinnedSnapshot} />
              <span class={pinnedSnapshot ? 'ink2' : 'mut'}>Pin snapshot</span>
            </label>
          </div>
        </div>
      {/if}
    </header>

    <!-- Conversation Stream -->
    <div class="chat-stream" bind:this={chatScrollEl}>
      {#if turns.length === 0 && !pendingQuestion}
        <div class="chat-empty">
          <div class="ce-head">
            <h2>Ask your memories</h2>
            <p class="mut">
              Every answer cites sealed memories and mints a verifiable proof. Open <strong class="ink">Options</strong> to test visibility locks{s.zk?.enabled ? ', local drafts, or Private ZK proofs' : ' or local drafts'}.
            </p>
          </div>
          <div class="starter-grid">
            {#each starterPrompts as sp, idx (sp.prompt)}
              <button
                type="button"
                class="starter-card"
                disabled={asking}
                in:fly={panelFly({ y: 7, duration: 190, delay: Math.min(idx * 35, 140) })}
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
            {@const rView = getRenderView(turn.id)}
            <div class="turn-pair" data-testid="playground-turn" in:fly={panelFly({ y: 10, duration: 220 })}>
              <div class="user-msg">
                <div class="um-bubble">
                  <p>{turn.question}</p>
                </div>
              </div>

              <div
                class="assistant-bubble"
                class:focused={isFocused}
                onclick={() => (activeTurnId = turn.id)}
                role="presentation"
              >
                {#if rView === 'app'}
                  <div in:fade={crispFade(140)}>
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
                      onCopyReceipt={(tok) => void copyText(`receipt: ${tok}`, 'Receipt')}
                      onProtocolEvent={appendProtocolTrace}
                    />
                  </div>
                {:else if rView === 'cli'}
                  <div
                    class="cli-preview"
                    data-testid="cli-markdown-preview"
                    in:fade={crispFade(140)}
                  >
                    <pre class="mono">{buildCliMarkdownPreview(turn)}</pre>
                  </div>
                {:else}
                  <div
                    class="cli-preview"
                    data-testid="raw-json-preview"
                    in:fade={crispFade(140)}
                  >
                    <pre class="mono">{JSON.stringify(
                      {
                        grounded: turn.grounded,
                        verdict: turn.verdict,
                        callerClearance: turn.callerClearance,
                        allowUnanchored: turn.allowUnanchored,
                        hiddenByClearance: turn.hiddenByClearance,
                        blockedUnanchored: turn.blockedUnanchored,
                        modelLabel: turn.modelLabel,
                        receiptToken: turn.receiptToken,
                        citationsChecked: turn.citationsChecked,
                        citationsMined: turn.citationsMined,
                        sources: turn.sources,
                        toolTrace: turn.toolTrace
                      },
                      null,
                      2
                    )}</pre>
                  </div>
                {/if}

                <div class="bubble-format-bar">
                  <div class="bf-left">
                    {#if turn.receiptToken}
                      <button
                        type="button"
                        class="bf-btn bf-verify"
                        data-testid="turn-inspect-tamper-btn"
                        onclick={(e) => {
                          e.stopPropagation()
                          onInspectReceipt(turn.receiptToken!)
                        }}
                      >
                        Inspect &amp; tamper-test →
                      </button>
                    {/if}
                  </div>
                  <div class="bf-right">
                    {#if rView === 'cli'}
                      <button
                        type="button"
                        class="bf-btn bf-copy"
                        onclick={(e) => {
                          e.stopPropagation()
                          void copyText(buildCliMarkdownPreview(turn), 'CLI markdown')
                        }}
                      >
                        Copy
                      </button>
                      <span class="bf-sep" aria-hidden="true">·</span>
                    {/if}
                    <div class="bf-group" role="group" aria-label="Answer preview format">
                      <button
                        type="button"
                        class="bf-btn"
                        class:on={rView === 'app'}
                        aria-pressed={rView === 'app'}
                        onclick={(e) => {
                          e.stopPropagation()
                          setRenderView(turn.id, 'app')
                        }}
                      >
                        MCP App
                      </button>
                      <span class="bf-sep" aria-hidden="true">·</span>
                      <button
                        type="button"
                        class="bf-btn"
                        class:on={rView === 'cli'}
                        aria-pressed={rView === 'cli'}
                        onclick={(e) => {
                          e.stopPropagation()
                          setRenderView(turn.id, 'cli')
                        }}
                      >
                        CLI Markdown
                      </button>
                      <span class="bf-sep" aria-hidden="true">·</span>
                      <button
                        type="button"
                        class="bf-btn"
                        class:on={rView === 'json'}
                        aria-pressed={rView === 'json'}
                        onclick={(e) => {
                          e.stopPropagation()
                          setRenderView(turn.id, 'json')
                        }}
                      >
                        Raw JSON
                      </button>
                    </div>
                  </div>
                </div>
              </div>
            </div>
          {/each}

          {#if asking && pendingQuestion}
            <div class="turn-pair pending-turn" aria-live="polite" in:fly={panelFly({ y: 8, duration: 190 })}>
              <div class="user-msg">
                <div class="um-bubble">
                  <p>{pendingQuestion}</p>
                </div>
              </div>
              <div class="thinking-card">
                <span class="think-dot" aria-hidden="true"></span>
                <span class="shimmer-txt sm">
                  {mode === 'local'
                    ? 'Checking SPV proofs, caller clearance & minting receipt…'
                    : 'Running live LLM over verified memories & minting receipt…'}
                </span>
              </div>
            </div>
          {/if}
        </div>
      {/if}
    </div>

    <!-- Bottom Composer -->
    <form class="chat-composer" onsubmit={(e) => void submitQuestion(e)}>
      <label class="sr-only" for="pg-chat-question">Ask a question to test Nektar memory grounding</label>
      <input
        id="pg-chat-question"
        type="text"
        class="chat-in"
        bind:value={questionInput}
        placeholder="Ask a question to test recall, clearance gates & receipt minting…"
        disabled={asking}
      />
      <button type="submit" class="btn-pri" disabled={asking || !questionInput.trim()}>
        {asking ? 'Testing…' : 'Test memory'}
      </button>
    </form>
  </section>

  <!-- Collapsible Right-Side Trace Drawer (Hidden by default for calm reading) -->
  {#if traceOpen}
    <aside class="trace-rail" aria-label="MCP and recall trace inspector" data-testid="playground-trace-rail">
      <div class="tr-head">
        <div class="tr-title">
          <span class="kicker">Recall trace</span>
          {#if inspectedTurn}
            <span class="mut xs mono">
              {inspectedTurn.grounded ? `${inspectedTurn.recalledFragments?.length ?? 0} cited` : '0 matched'}
            </span>
          {/if}
        </div>
        {#if inspectedTurn?.receiptToken}
          <div class="tr-acts">
            <button
              type="button"
              class="link-act"
              disabled={proving}
              onclick={() => void exportTurnReceipt(inspectedTurn)}
            >
              {proving ? '…' : '.receipt.json'}
            </button>
            <button type="button" class="link-act amber" onclick={() => onInspectReceipt(inspectedTurn.receiptToken!)}>
              Verify →
            </button>
          </div>
        {/if}
      </div>

      {#if !inspectedTurn}
        <div class="empty-trace xs mut">
          Ask a question on the left to inspect cited memories, derivation steps, and protocol logs.
        </div>
      {:else}
        {#if inspectedTurn.grounded && inspectedTurn.receiptToken}
          <div class="tr-save-bar">
            {#if inspectedTurn.derivedVertex}
              <button
                type="button"
                class="save-done-btn xs"
                data-testid="derived-saved-link"
                onclick={() => onOpenMemory(inspectedTurn.derivedVertex!.shard, inspectedTurn.derivedVertex!.seq)}
              >
                <span class="ok">Saved as knowledge</span>
                <span class="mono mut">→ {prettyMemoryName(inspectedTurn.derivedVertex.shard)} #{inspectedTurn.derivedVertex.seq}</span>
              </button>
            {:else}
              <span class="xs mut">Keep this answer as memory</span>
              <button
                type="button"
                class="save-kn-btn"
                data-testid="save-derived-btn"
                disabled={savingDerivedTurnId === inspectedTurn.id}
                onclick={() => void saveTurnAsDerivedKnowledge(inspectedTurn)}
              >
                {savingDerivedTurnId === inspectedTurn.id ? 'Saving…' : 'Save as knowledge'}
              </button>
            {/if}
          </div>
        {/if}

        {#if (inspectedTurn.hiddenByClearance ?? 0) > 0 || (inspectedTurn.blockedUnanchored ?? 0) > 0}
          <div class="gate-notice" data-testid="trace-gate-notice">
            {#if (inspectedTurn.hiddenByClearance ?? 0) > 0}
              <div class="gn-row">
                <span class="xs amber">
                  <strong>{inspectedTurn.hiddenByClearance}</strong> {inspectedTurn.hiddenByClearance === 1 ? 'memory' : 'memories'} hidden above {clearanceTierForLevel(inspectedTurn.callerClearance ?? 25).label}
                </span>
                {#if (inspectedTurn.callerClearance ?? 25) < 50}
                  <button
                    type="button"
                    class="link-act amber xs"
                    disabled={asking}
                    onclick={() => void retryWithGates(inspectedTurn.question, 50, inspectedTurn.allowUnanchored)}
                  >
                    Retry as Confidential →
                  </button>
                {/if}
              </div>
            {/if}
            {#if (inspectedTurn.blockedUnanchored ?? 0) > 0}
              <div class="gn-row">
                <span class="xs amber">
                  <strong>{inspectedTurn.blockedUnanchored}</strong> unsealed {inspectedTurn.blockedUnanchored === 1 ? 'draft' : 'drafts'} blocked
                </span>
                {#if !inspectedTurn.allowUnanchored}
                  <button
                    type="button"
                    class="link-act amber xs"
                    disabled={asking}
                    onclick={() => void retryWithGates(inspectedTurn.question, inspectedTurn.callerClearance, true)}
                  >
                    Retry + Drafts →
                  </button>
                {/if}
              </div>
            {/if}
          </div>
        {/if}

        <!-- 1. Cited Memories (Human-First) -->
        <div class="recalled-list">
          {#each inspectedTurn.recalledFragments ?? [] as frag, idx (`${inspectedTurn.id}-${frag.shard}#${frag.seq}`)}
            <button
              type="button"
              class="rec-item"
              in:fly={panelFly({ y: 6, duration: 180, delay: Math.min(idx * 32, 160) })}
              onclick={() => onOpenMemory(frag.shard, frag.seq)}
            >
              <div class="ri-top">
                <strong class="ri-name">{prettyMemoryName(frag.shard)}</strong>
                <span class="xs" class:ok={frag.settled} class:amber={!frag.settled}>
                  {frag.settled ? 'Sealed' : 'Draft'}
                </span>
              </div>
              <p class="ri-snip">{firstLine(frag.text, 96)}</p>
            </button>
          {:else}
            <div class="empty-trace xs mut">
              No memory fragments matched ({clearanceTierForLevel(inspectedTurn.callerClearance ?? 25).label} · {inspectedTurn.allowUnanchored ? '+ Drafts' : 'Sealed only'}).
            </div>
          {/each}
        </div>

        <!-- 2. Expandable Proof & Derivation -->
        {#if inspectedTurn.derivationSteps && inspectedTurn.derivationSteps.length > 0}
          <div class="deriv-box">
            <button
              type="button"
              class="deriv-toggle"
              data-testid="trace-derivation-toggle"
              aria-expanded={showDerivationTree}
              onclick={() => (showDerivationTree = !showDerivationTree)}
            >
              <span class="xs">
                <strong>Why?</strong> · {inspectedTurn.derivationSteps.length}-step derivation
                {#if inspectedTurn.proofMode === 'zk_private'}
                  <span class="ok"> · Private ZK</span>
                {/if}
              </span>
              <span class="mut xs">{showDerivationTree ? '▾' : '▸'}</span>
            </button>
            {#if showDerivationTree}
              <div class="deriv-tree" data-testid="trace-derivation-tree">
                {#each inspectedTurn.derivationSteps as ds (ds.step)}
                  <div class="deriv-step">
                    <div class="ds-top mono xs">
                      <span class="amber ds-rule">#{ds.step} · {ds.rule}</span>
                      <span class="ds-meta" class:ok={ds.causalClosed} class:bad={!ds.causalClosed}>
                        {ds.premiseBlock ? `Block #${ds.premiseBlock.toLocaleString()}` : 'τ'} · {ds.causalClosed ? 'causal ✓' : 'causal ✗'}
                      </span>
                    </div>
                    <div class="xs mut">Premise: <span class="ink2 mono">{ds.premiseRef}</span></div>
                    <div class="xs ink2">→ {ds.conclusion}</div>
                  </div>
                {/each}
              </div>
            {/if}
          </div>
        {/if}

        <!-- 3. Expandable Protocol & Automaton Log -->
        {#if (inspectedTurn.automatonSteps && inspectedTurn.automatonSteps.length > 0) || (inspectedTurn.toolTrace && inspectedTurn.toolTrace.length > 0)}
          <div class="deriv-box">
            <button
              type="button"
              class="deriv-toggle"
              data-testid="trace-protocol-toggle"
              aria-expanded={showProtocolLog}
              onclick={() => (showProtocolLog = !showProtocolLog)}
            >
              <span class="xs">Protocol &amp; automaton log ({inspectedTurn.toolTrace?.length ?? 0})</span>
              <span class="mut xs">{showProtocolLog ? '▾' : '▸'}</span>
            </button>
            {#if showProtocolLog}
              {#if inspectedTurn.automatonSteps && inspectedTurn.automatonSteps.length > 0}
                <div class="auto-strip" data-testid="trace-automaton-bar">
                  <div class="auto-nodes mono xs">
                    {#each inspectedTurn.automatonSteps as st, sIdx (st.state)}
                      {#if sIdx > 0}<span class="mut2" aria-hidden="true">→</span>{/if}
                      <span
                        class="auto-node"
                        class:ok={st.status === 'done'}
                        class:amber={st.status === 'active'}
                        class:bad={st.status === 'rejected'}
                        title={st.detail}
                      >
                        {st.label}
                      </span>
                    {/each}
                  </div>
                </div>
              {/if}
              {#if inspectedTurn.toolTrace && inspectedTurn.toolTrace.length > 0}
                <div class="trace-steps">
                  {#each inspectedTurn.toolTrace as step, idx (`${inspectedTurn.id}-${idx}-${step.tool}`)}
                    {@const isGateStep = step.tool === 'spv-gate' || step.tool === 'clearance-gate'}
                    <div class="ts-row" class:gate-step={isGateStep}>
                      <span class="ts-tool mono" class:amber={isGateStep && /blocked|hidden/i.test(step.detail)}>{step.tool}</span>
                      <span class="ts-ms mono num mut">{step.ms}ms</span>
                      <span class="ts-det xs mut">{step.detail}</span>
                    </div>
                  {/each}
                </div>
              {/if}
            {/if}
          </div>
        {/if}
      {/if}
    </aside>
  {/if}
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
  .chat-layout {
    display: grid;
    grid-template-columns: minmax(0, 1fr);
    gap: 1rem;
    align-items: start;
    max-width: 880px;
    margin: 0 auto;
  }
  .chat-layout.trace-open {
    max-width: none;
    grid-template-columns: minmax(0, 1fr) 320px;
  }
  .chat-main {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    min-height: 580px;
    max-height: calc(100vh - 168px);
    overflow: hidden;
  }
  .bar-toggle {
    background: transparent;
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.24rem 0.62rem;
    font-size: 12px;
    font-weight: 500;
    color: var(--ink2);
    cursor: pointer;
    white-space: nowrap;
    transition: border-color 140ms var(--ease), color 140ms var(--ease), background-color 140ms var(--ease);
  }
  .bar-toggle:hover {
    color: var(--ink);
    border-color: var(--ink2);
  }
  .bar-toggle.on {
    background: var(--surf2);
    color: var(--ink);
    border-color: var(--amber-line);
  }
  .cb-drawer {
    display: flex;
    flex-direction: column;
    gap: 0.55rem;
    padding-top: 0.6rem;
    border-top: 1px solid var(--line);
  }
  .cb-drawer-row {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.5rem 0.9rem;
  }
  .pf-link {
    display: inline-flex;
    align-items: center;
    gap: 0.35rem;
    background: none;
    border: 0;
    padding: 0;
    color: var(--mut);
    cursor: pointer;
    margin-left: auto;
  }
  .pf-link:hover {
    color: var(--ink);
  }
  .dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--mut);
    opacity: 0.5;
    flex-shrink: 0;
  }
  .dot.ok {
    background: var(--ok);
    opacity: 1;
  }
  .dot.warn {
    background: var(--amber);
    opacity: 1;
  }
  .mini-act {
    background: none;
    border: 1px solid var(--line2);
    border-radius: 4px;
    padding: 0.1rem 0.42rem;
    font-size: 11px;
    color: var(--amber);
    cursor: pointer;
  }
  .mini-act:hover:not(:disabled) {
    border-color: var(--amber);
  }
  .chat-bar {
    display: flex;
    flex-direction: column;
    gap: 0.48rem;
    padding: 0.62rem 0.95rem;
    border-bottom: 1px solid var(--line);
  }
  .cb-row {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.55rem;
  }
  .gate-ctrl {
    display: inline-flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.42rem;
  }
  .gate-lbl {
    font-weight: 500;
    white-space: nowrap;
  }
  .pin-chk {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
    cursor: pointer;
    user-select: none;
  }
  .pin-chk input {
    accent-color: var(--amber);
    margin: 0;
  }
  .auto-strip {
    display: flex;
    flex-direction: column;
    gap: 0.3rem;
    padding: 0.55rem 0.85rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .auto-nodes {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.28rem;
  }
  .auto-node {
    font-weight: 600;
  }
  .deriv-box {
    border-bottom: 1px solid var(--line);
  }
  .deriv-toggle {
    width: 100%;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    background: transparent;
    border: 0;
    padding: 0.52rem 0.85rem;
    color: var(--ink2);
    cursor: pointer;
    text-align: left;
  }
  .deriv-toggle:hover {
    background: var(--row-hover);
  }
  .deriv-tree {
    display: flex;
    flex-direction: column;
    gap: 0.42rem;
    padding: 0 0.85rem 0.65rem;
  }
  .deriv-step {
    display: flex;
    flex-direction: column;
    gap: 0.18rem;
    padding: 0.48rem 0.6rem;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
  }
  .ds-top {
    display: flex;
    flex-wrap: wrap;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.14rem 0.5rem;
  }
  .ds-rule {
    word-break: break-word;
  }
  .ds-meta {
    white-space: nowrap;
    font-size: 10.5px;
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
  .cb-left {
    display: flex;
    align-items: baseline;
    flex-wrap: wrap;
    gap: 0.45rem;
  }
  .cb-title {
    font-size: 13.5px;
    font-weight: 600;
  }
  .cb-controls {
    display: flex;
    align-items: center;
    flex-wrap: wrap;
    gap: 0.5rem;
  }
  .ink {
    color: var(--ink);
    font-weight: 600;
  }
  .seg {
    display: inline-flex;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 2px;
  }
  .seg button {
    background: none;
    border: 0;
    padding: 0.22rem 0.56rem;
    border-radius: 4px;
    font-size: 11.5px;
    color: var(--mut);
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), color 140ms var(--ease), transform 110ms var(--ease);
  }
  .seg button:hover {
    color: var(--ink);
  }
  .seg button:active {
    transform: scale(0.97);
  }
  .seg-sm button {
    padding: 0.14rem 0.45rem;
    font-size: 11px;
  }
  .seg button.on {
    background: var(--surf);
    color: var(--ink);
    font-weight: 600;
    box-shadow: 0 1px 2px rgba(0, 0, 0, 0.14);
  }
  .chat-stream {
    flex: 1;
    overflow-y: auto;
    padding: 1rem 1.05rem;
    display: flex;
    flex-direction: column;
    gap: 1rem;
  }
  .chat-empty {
    margin: auto 0;
    display: flex;
    flex-direction: column;
    gap: 1rem;
    max-width: 680px;
  }
  .ce-head h2 {
    margin: 0 0 0.35rem;
    font-size: 17px;
    font-weight: 600;
  }
  .ce-head p {
    margin: 0;
    font-size: 13px;
    line-height: 1.5;
  }
  .starter-grid {
    display: grid;
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0.6rem;
  }
  .starter-card {
    text-align: left;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    padding: 0.68rem 0.8rem;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.28rem;
    transition:
      border-color 160ms var(--ease),
      background-color 160ms var(--ease),
      transform 150ms var(--ease);
  }
  .starter-card:hover:not(:disabled) {
    border-color: var(--amber);
    transform: translateY(-1px);
  }
  .starter-card:active:not(:disabled) {
    transform: scale(0.985);
  }
  .thinking-card {
    display: inline-flex;
    align-items: center;
    gap: 0.55rem;
    align-self: flex-start;
    padding: 0.58rem 0.85rem;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 10px 10px 10px 2px;
  }
  .think-dot {
    width: 7px;
    height: 7px;
    border-radius: 50%;
    background: var(--amber);
    flex-shrink: 0;
    animation: nektar-sonar 1.4s cubic-bezier(0.22, 1, 0.36, 1) infinite;
  }
  .shimmer-txt {
    display: inline-block;
    background: linear-gradient(90deg, var(--mut) 0%, var(--ink) 46%, var(--mut) 92%);
    background-size: 200% 100%;
    -webkit-background-clip: text;
    background-clip: text;
    color: transparent;
    animation: nektar-shimmer 2.1s linear infinite;
  }
  .sc-top {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.4rem;
  }
  .sc-lbl {
    font-size: 12.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .sc-q {
    line-height: 1.38;
  }
  .turns {
    display: flex;
    flex-direction: column;
    gap: 1rem;
  }
  .turn-pair {
    display: flex;
    flex-direction: column;
    gap: 0.45rem;
  }
  .user-msg {
    display: flex;
    justify-content: flex-end;
  }
  .um-bubble {
    max-width: 82%;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 10px 10px 2px 10px;
    padding: 0.55rem 0.8rem;
  }
  .um-bubble p {
    margin: 0;
    font-size: 13.5px;
    line-height: 1.45;
  }
  .assistant-bubble {
    position: relative;
    width: 100%;
    max-width: 88%;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 10px 10px 10px 2px;
  }
  .cli-preview {
    padding: 0.65rem 0.85rem 0.25rem;
    overflow-x: auto;
  }
  .cli-preview pre {
    margin: 0;
    font-size: 12px;
    line-height: 1.5;
    white-space: pre-wrap;
    word-break: break-word;
    color: var(--ink);
  }
  .bubble-format-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    flex-wrap: wrap;
    gap: 0.45rem;
    padding: 0.34rem 0.85rem 0.45rem;
    border-top: 1px solid var(--line);
    background: var(--bg-deep);
    opacity: 0.85;
    transition: opacity 150ms var(--ease);
  }
  .assistant-bubble:hover .bubble-format-bar,
  .assistant-bubble:focus-within .bubble-format-bar {
    opacity: 1;
  }
  .bf-left,
  .bf-right {
    display: inline-flex;
    align-items: center;
    gap: 0.32rem;
  }
  .bf-group {
    display: inline-flex;
    align-items: center;
    gap: 0.28rem;
  }
  .bf-btn {
    background: none;
    border: 0;
    padding: 1px 2px;
    font-family: var(--sans);
    font-size: 11px;
    font-weight: 400;
    color: var(--mut);
    cursor: pointer;
    white-space: nowrap;
    transition: color 130ms var(--ease);
  }
  .bf-btn:hover {
    color: var(--ink);
  }
  .bf-btn.on {
    color: var(--ink2);
    font-weight: 600;
  }
  .bf-btn.bf-verify {
    color: var(--amber);
    font-weight: 600;
  }
  .bf-btn.bf-verify:hover {
    text-decoration: underline;
    text-underline-offset: 2px;
  }
  .bf-sep {
    font-size: 10px;
    color: var(--mut);
    opacity: 0.45;
    user-select: none;
  }
  .chat-composer {
    display: flex;
    gap: 0.55rem;
    padding: 0.7rem 0.9rem;
    border-top: 1px solid var(--line);
    background: var(--surf2);
  }
  .chat-in {
    flex: 1;
    min-width: 0;
    background: var(--surf);
    border: 1px solid var(--line2);
    border-radius: 6px;
    padding: 0.55rem 0.78rem;
    color: var(--ink);
    font-size: 13.5px;
    transition: border-color 140ms var(--ease);
  }
  .chat-in:focus {
    outline: none;
    border-color: var(--amber);
  }
  .btn-pri {
    background: var(--amber);
    color: var(--on-amber);
    border: 0;
    border-radius: 6px;
    padding: 0.5rem 0.95rem;
    font-size: 13px;
    font-weight: 600;
    cursor: pointer;
    white-space: nowrap;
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
  .trace-rail {
    background: var(--surf);
    border: 1px solid var(--line);
    border-radius: var(--radius);
    display: flex;
    flex-direction: column;
    overflow: hidden;
  }
  .tr-head {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.65rem 0.85rem;
    border-bottom: 1px solid var(--line);
  }
  .tr-title {
    display: flex;
    align-items: baseline;
    gap: 0.4rem;
  }
  .tr-acts {
    display: flex;
    align-items: center;
    gap: 0.6rem;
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
  .link-act:hover:not(:disabled) {
    color: var(--ink);
  }
  .link-act.amber {
    color: var(--amber);
  }
  .empty-trace {
    padding: 0.9rem;
    line-height: 1.5;
  }
  .tr-save-bar {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 0.5rem;
    padding: 0.52rem 0.85rem;
    border-bottom: 1px solid var(--line);
    background: var(--surf2);
  }
  .save-kn-btn {
    background: transparent;
    border: 1px solid var(--amber-line);
    border-radius: 5px;
    padding: 0.22rem 0.56rem;
    font-size: 11.5px;
    font-weight: 600;
    color: var(--amber);
    cursor: pointer;
    white-space: nowrap;
    transition: background-color 140ms var(--ease), border-color 140ms var(--ease);
  }
  .save-kn-btn:hover:not(:disabled) {
    background: var(--amber-soft);
    border-color: var(--amber);
  }
  .save-kn-btn:disabled {
    opacity: 0.55;
    cursor: default;
  }
  .save-done-btn {
    display: flex;
    align-items: baseline;
    justify-content: space-between;
    gap: 0.45rem;
    width: 100%;
    background: none;
    border: 0;
    padding: 0;
    text-align: left;
    cursor: pointer;
  }
  .save-done-btn:hover .mono {
    color: var(--ink);
  }
  .gate-notice {
    display: flex;
    flex-direction: column;
    gap: 0.4rem;
    padding: 0.58rem 0.85rem;
    border-bottom: 1px solid var(--line);
    background: var(--amber-soft);
  }
  .gn-row {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: 0.22rem;
    line-height: 1.4;
  }
  .trace-steps {
    display: flex;
    flex-direction: column;
    gap: 0.35rem;
    padding: 0.7rem 0.85rem;
    border-bottom: 1px solid var(--line);
  }
  .ts-row {
    display: grid;
    grid-template-columns: auto 1fr;
    gap: 0.1rem 0.45rem;
    align-items: baseline;
  }
  .ts-tool {
    font-size: 11.5px;
    font-weight: 600;
    color: var(--ink);
  }
  .ts-tool.amber {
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
    padding: 0.55rem;
    gap: 0.45rem;
    max-height: 400px;
    overflow-y: auto;
  }
  .rec-item {
    text-align: left;
    background: var(--surf2);
    border: 1px solid var(--line);
    border-radius: 6px;
    padding: 0.55rem 0.68rem;
    cursor: pointer;
    display: flex;
    flex-direction: column;
    gap: 0.22rem;
    transition: border-color 140ms var(--ease), transform 140ms var(--ease);
  }
  .rec-item:hover {
    border-color: var(--line2);
    transform: translateY(-1px);
  }
  .rec-item:active {
    transform: scale(0.985);
  }
  .ri-top {
    display: flex;
    justify-content: space-between;
    align-items: baseline;
    gap: 0.4rem;
  }
  .ri-name {
    font-size: 12.5px;
    color: var(--ink);
  }
  .ri-snip {
    margin: 0;
    font-size: 12px;
    color: var(--ink2);
    line-height: 1.4;
  }
  @media (max-width: 960px) {
    .chat-layout {
      grid-template-columns: 1fr;
    }
    .starter-grid {
      grid-template-columns: 1fr;
    }
  }
</style>
