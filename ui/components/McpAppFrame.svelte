<script lang="ts" module>
  import { mcpJsonRpc } from '../lib/api'

  const resourceHtmlCache = new Map<string, Promise<string>>()

  export async function loadMcpAppResource(uri: string): Promise<string> {
    let pending = resourceHtmlCache.get(uri)
    if (!pending) {
      pending = mcpJsonRpc<{ contents?: Array<{ uri?: string; mimeType?: string; text?: string }> }>(
        'resources/read',
        { uri },
        `res-${Date.now()}`
      )
        .then((r) => {
          const html = r.data.result?.contents?.[0]?.text
          if (!r.ok || !html) {
            throw new Error(r.data.error?.message || `Could not load MCP App ${uri}`)
          }
          return html
        })
        .catch((err) => {
          resourceHtmlCache.delete(uri)
          throw err
        })
      resourceHtmlCache.set(uri, pending)
    }
    return pending
  }
</script>

<script lang="ts">
  import { onMount } from 'svelte'
  import type { PlaygroundToolTrace, PlaygroundTurn } from '../lib/types'
  import type { ResolvedTheme } from '../lib/theme'
  import { validateSep1865GuestMessage } from '../lib/playground'

  interface Props {
    resourceUri?: string
    turn: PlaygroundTurn
    marketEnabled: boolean
    theme?: ResolvedTheme
    focused?: boolean
    onFocus?: () => void
    onOpenMemory: (shard: string, seq?: number, opts?: { receipt?: string; cite?: number }) => void
    onInspectReceipt: (token: string) => void
    onRememberFact: (text: string, retestQuestion: string) => Promise<void>
    onAskMarket: (question: string) => Promise<void>
    onCopyReceipt: (token: string) => void
    onProtocolEvent?: (turnId: string, step: PlaygroundToolTrace) => void
  }

  let {
    resourceUri = 'ui://nektar/grounded-answer',
    turn,
    marketEnabled,
    theme = 'dark',
    focused = false,
    onFocus,
    onOpenMemory,
    onInspectReceipt,
    onRememberFact,
    onAskMarket,
    onCopyReceipt,
    onProtocolEvent
  }: Props = $props()

  let iframeEl = $state<HTMLIFrameElement | null>(null)
  let appHtml = $state('')
  let loadError = $state('')
  let frameHeight = $state(172)
  let guestReady = $state(false)
  let initializedAt = 0

  function postToGuest(payload: Record<string, unknown>) {
    if (!iframeEl?.contentWindow) return
    const plain = JSON.parse(JSON.stringify(payload)) as Record<string, unknown>
    iframeEl.contentWindow.postMessage(plain, '*')
  }

  function pushToolResult() {
    if (!guestReady || !iframeEl?.contentWindow) return
    postToGuest({
      jsonrpc: '2.0',
      method: 'ui/notifications/tool-input',
      params: {
        name: turn.mcpApp?.toolName || 'groundedAnswer',
        arguments: { question: turn.question, scope: turn.scope }
      }
    })
    postToGuest({
      jsonrpc: '2.0',
      method: 'ui/notifications/tool-result',
      params: {
        structuredContent: {
          question: turn.question,
          scope: turn.scope,
          modelLabel: turn.modelLabel,
          grounded: turn.grounded,
          verdict: turn.verdict,
          answer: turn.answer,
          receiptToken: turn.receiptToken,
          verifyUrl: turn.verifyUrl,
          verifiedSpans: turn.verifiedSpans ?? [],
          sources: turn.sources ?? [],
          citationsChecked: turn.citationsChecked,
          citationsMined: turn.citationsMined,
          truthNote: turn.truthNote,
          error: turn.error,
          marketEnabled
        }
      }
    })
  }

  $effect(() => {
    // Re-push whenever turn payload or marketEnabled changes after guest handshake
    const _dep = `${turn.id}:${turn.answer.length}:${turn.receiptToken ?? ''}:${marketEnabled}`
    if (_dep && guestReady) {
      pushToolResult()
    }
  })

  $effect(() => {
    const activeTheme = theme
    if (guestReady && iframeEl?.contentWindow) {
      postToGuest({
        jsonrpc: '2.0',
        method: 'ui/notifications/host-context-changed',
        params: { theme: activeTheme }
      })
    }
  })

  onMount(() => {
    let alive = true
    initializedAt = performance.now()

    const onMessage = (event: MessageEvent) => {
      if (!iframeEl || event.source !== iframeEl.contentWindow) return
      const parsed = validateSep1865GuestMessage(event.data)
      if (!parsed) return

      if (parsed.kind === 'initialize') {
        postToGuest({
          jsonrpc: '2.0',
          id: parsed.id,
          result: {
            hostInfo: { name: 'nektar-playground', version: '0.1.0' },
            hostCapabilities: { toolsCall: true, message: true },
            theme,
            hostContext: { theme },
            protocolVersion: '2026-01-26'
          }
        })
        return
      }

      if (parsed.kind === 'initialized') {
        guestReady = true
        const ms = Math.max(1, Math.round(performance.now() - initializedAt))
        onProtocolEvent?.(turn.id, {
          tool: 'SEP-1865 app',
          ms,
          detail: `Mounted ${resourceUri} via postMessage`
        })
        pushToolResult()
        return
      }

      if (parsed.kind === 'size-changed') {
        frameHeight = parsed.height
        return
      }

      if (parsed.kind === 'tools-call') {
        const name = parsed.name
        const args = parsed.arguments

        if (name === 'memory' && typeof args.shard === 'string') {
          const recTok =
            typeof args.receipt === 'string' && args.receipt.trim()
              ? args.receipt.trim()
              : turn.receiptToken
          const citeNum = typeof args.cite === 'number' && args.cite > 0 ? args.cite : undefined
          onOpenMemory(args.shard, typeof args.seq === 'number' ? args.seq : undefined, {
            receipt: recTok,
            cite: citeNum
          })
          postToGuest({ jsonrpc: '2.0', id: parsed.id, result: { ok: true } })
          return
        }

        if (name === 'verify' && typeof args.token === 'string') {
          onInspectReceipt(args.token)
          postToGuest({ jsonrpc: '2.0', id: parsed.id, result: { ok: true } })
          return
        }

        if (name === 'remember' && typeof args.text === 'string') {
          void onRememberFact(args.text, String(args.retestQuestion || turn.question)).then(() => {
            postToGuest({ jsonrpc: '2.0', id: parsed.id, result: { ok: true } })
          })
          return
        }

        postToGuest({
          jsonrpc: '2.0',
          id: parsed.id,
          error: { code: -32601, message: `Unsupported host tool call: ${name}` }
        })
        return
      }

      if (parsed.kind === 'ui-message') {
        const meta = parsed.meta
        if (meta.action === 'copy_receipt' && typeof meta.token === 'string') {
          onCopyReceipt(meta.token)
        } else if (meta.action === 'ask_market') {
          void onAskMarket(String(meta.question || turn.question))
        }
        postToGuest({ jsonrpc: '2.0', id: parsed.id, result: { ok: true } })
      }
    }

    window.addEventListener('message', onMessage)

    void loadMcpAppResource(resourceUri)
      .then((html) => {
        if (!alive) return
        appHtml = html
      })
      .catch((err) => {
        if (!alive) return
        loadError = err instanceof Error ? err.message : 'Could not render MCP App'
      })

    return () => {
      alive = false
      window.removeEventListener('message', onMessage)
    }
  })
</script>

<!-- svelte-ignore a11y_click_events_have_key_events -->
<!-- svelte-ignore a11y_no_static_element_interactions -->
<div class="mcp-host-wrap" class:focused onclick={() => onFocus?.()}>
  {#if loadError}
    <div class="mcp-err xs mono">MCP App error ({resourceUri}): {loadError}</div>
  {:else if appHtml}
    {#if !guestReady}
      <div class="mcp-loading mcp-skeleton xs mono" aria-hidden="true">
        <span class="shimmer-txt">Mounting {resourceUri}…</span>
      </div>
    {/if}
    <iframe
      bind:this={iframeEl}
      class="mcp-app-frame"
      class:ready={guestReady}
      data-testid="mcp-app-frame"
      data-ready={guestReady ? 'true' : 'false'}
      data-mcp-uri={resourceUri}
      title={`Nektar SEP-1865 MCP App for ${turn.question}`}
      sandbox="allow-scripts"
      srcdoc={appHtml}
      style={`height: ${frameHeight}px;`}
    ></iframe>
  {:else}
    <div class="mcp-loading mcp-skeleton xs mono">
      <span class="shimmer-txt">Loading {resourceUri}…</span>
    </div>
  {/if}
</div>

<style>
  .mcp-host-wrap {
    position: relative;
    border-radius: 12px;
    border: 1px solid transparent;
    transition: border-color 160ms var(--ease), box-shadow 180ms var(--ease);
  }
  .mcp-host-wrap.focused {
    border-color: var(--line2);
  }
  .mcp-app-frame {
    display: block;
    width: 100%;
    border: 0;
    border-radius: 11px;
    background: var(--bg-deep);
    color-scheme: inherit;
    overflow: hidden;
    opacity: 0.01;
    transform: translateY(3px);
    transition:
      height 180ms var(--ease),
      opacity 180ms var(--ease),
      transform 200ms var(--ease);
  }
  .mcp-app-frame.ready {
    opacity: 1;
    transform: translateY(0);
  }
  .mcp-loading,
  .mcp-err {
    background: var(--bg-deep);
    border: 1px solid var(--line);
    border-radius: 11px;
    padding: 0.9rem 1rem;
  }
  .mcp-skeleton {
    position: relative;
    overflow: hidden;
  }
  .shimmer-txt {
    display: inline-block;
    background: linear-gradient(90deg, var(--mut) 0%, var(--ink) 45%, var(--mut) 90%);
    background-size: 200% 100%;
    -webkit-background-clip: text;
    background-clip: text;
    color: transparent;
    animation: nektar-shimmer 2.1s linear infinite;
  }
  .mcp-err {
    color: var(--bad);
    border-color: var(--bad-line);
  }
</style>
