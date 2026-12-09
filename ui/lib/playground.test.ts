import assert from 'node:assert/strict'
import test from 'node:test'
import type { DockClient, DockVerifyClientReport, FeedFragment, PlaygroundTurn } from './types.ts'
import {
  buildCliMarkdownPreview,
  buildMcpToolPresets,
  buildStarterPrompts,
  filterDockClients,
  isDockLiveState,
  parseMcpGroundedResult,
  summarizeDockVerification,
  validateSep1865GuestMessage
} from './playground.ts'

test('buildStarterPrompts prioritizes bought memories and appends refusal check', () => {
  const feed: FeedFragment[] = [
    {
      shard: 'refund-policy',
      seq: 1,
      hdp: 'h1',
      text: 'Customer #4821 approved for $500 refund.',
      level: 1,
      batchN: 1,
      createdAt: 1000,
      origin: 'authored'
    },
    {
      shard: 'bought/pgbouncer',
      seq: 1,
      hdp: 'h2',
      text: 'Drain PgBouncer pools before failover.',
      level: 1,
      batchN: 1,
      createdAt: 1001,
      origin: 'bought',
      purchase: {
        sellerHandle: 'ops@nektar.run',
        sellerPub: '02abc',
        hubName: 'overlay',
        hubUrl: 'https://overlay.nektar.run',
        priceSats: 50,
        dealTxid: 'tx1',
        purchasedAt: 1001,
        offerTitle: 'PgBouncer Failover Runbook'
      }
    }
  ]

  const prompts = buildStarterPrompts(feed)
  assert.equal(prompts[0].tag, 'bought')
  assert.match(prompts[0].label, /PgBouncer Failover Runbook/)
  assert.equal(prompts[prompts.length - 1].tag, 'test')
  assert.match(prompts[prompts.length - 1].prompt, /Mars orbital telemetry/)
})

test('parseMcpGroundedResult handles structuredContent and JSON text fallback', () => {
  const direct = parseMcpGroundedResult({
    structuredContent: { grounded: true, answer: 'Refund approved', receiptToken: 'nektarr1.abc' }
  })
  assert.equal(direct?.grounded, true)
  assert.equal(direct?.receiptToken, 'nektarr1.abc')

  const fallback = parseMcpGroundedResult({
    content: [{ type: 'text', text: JSON.stringify({ grounded: false, verdict: 'ungrounded', answer: 'No match' }) }]
  })
  assert.equal(fallback?.grounded, false)
  assert.equal(fallback?.verdict, 'ungrounded')

  assert.equal(parseMcpGroundedResult({ content: [{ type: 'text', text: 'plain text' }] }), undefined)
})

test('validateSep1865GuestMessage validates JSON-RPC frames and clamps iframe height', () => {
  assert.equal(validateSep1865GuestMessage(null), null)
  assert.equal(validateSep1865GuestMessage({ jsonrpc: '1.0', method: 'ui/initialize' }), null)

  const init = validateSep1865GuestMessage({ jsonrpc: '2.0', id: 7, method: 'ui/initialize' })
  assert.deepEqual(init, { kind: 'initialize', id: 7 })

  const small = validateSep1865GuestMessage({ jsonrpc: '2.0', method: 'ui/notifications/size-changed', params: { height: 55 } })
  assert.deepEqual(small, { kind: 'size-changed', height: 96 })

  const huge = validateSep1865GuestMessage({ jsonrpc: '2.0', method: 'ui/notifications/size-changed', params: { height: 9999 } })
  assert.deepEqual(huge, { kind: 'size-changed', height: 760 })

  const call = validateSep1865GuestMessage({
    jsonrpc: '2.0',
    id: 'c1',
    method: 'tools/call',
    params: { name: 'verify', arguments: { token: 'nektarr1.xyz' } }
  })
  assert.deepEqual(call, { kind: 'tools-call', id: 'c1', name: 'verify', arguments: { token: 'nektarr1.xyz' } })
})

test('summarizeDockVerification and filterDockClients prioritize repair then live clients', () => {
  const clients: DockClient[] = [
    {
      id: 'cursor',
      label: 'Cursor',
      tier: 'L2',
      tierLabel: 'MCP + Hooks',
      summary: '',
      configPath: '~/.cursor/mcp.json',
      detected: true,
      docked: true,
      health: 'disabled',
      issues: ['Disabled in mcp-disabled.json'],
      oneClick: true
    },
    {
      id: 'claude',
      label: 'Claude Code',
      tier: 'L2',
      tierLabel: 'MCP + Hooks',
      summary: '',
      configPath: '~/.claude.json',
      detected: true,
      docked: true,
      health: 'verified',
      calls: 3,
      oneClick: true
    },
    {
      id: 'zed',
      label: 'Zed',
      tier: 'L1',
      tierLabel: 'MCP Tools',
      summary: '',
      configPath: '~/.config/zed/settings.json',
      detected: false,
      docked: false,
      oneClick: true
    }
  ]

  const reports: Record<string, DockVerifyClientReport> = {}
  const summary = summarizeDockVerification(clients, reports)
  assert.equal(summary.total, 3)
  assert.equal(summary.detected, 2)
  assert.equal(summary.live, 1)
  assert.equal(summary.needsAttention, 1)

  const detectedOrder = filterDockClients(clients, 'detected', reports).map((c) => c.id)
  assert.deepEqual(detectedOrder, ['cursor', 'claude'])
  assert.deepEqual(
    filterDockClients(clients, 'attention', reports).map((c) => c.id),
    ['cursor']
  )
  assert.deepEqual(
    filterDockClients(clients, 'live', reports).map((c) => c.id),
    ['claude']
  )

  // Fresh SSE live calls must override a stale cached waiting report.
  const staleWaitingReport: DockVerifyClientReport = {
    clientId: 'cursor',
    label: 'Cursor',
    tierLabel: 'MCP + Hooks',
    overall: 'needs_repair',
    detected: true,
    docked: true,
    oneClick: true,
    configPath: '~/.cursor/mcp.json',
    layers: [
      { name: 'config', status: 'fail', detail: 'stale' },
      { name: 'live', status: 'waiting', detail: 'no live calls yet' }
    ]
  }
  assert.equal(isDockLiveState({ ...clients[0], calls: 2, lastSeenAt: Date.now() }, staleWaitingReport), true)
})

test('buildCliMarkdownPreview renders refLinkedAnswer + receipt footer or honest ungrounded notice', () => {
  const groundedTurn: PlaygroundTurn = {
    id: 't1',
    question: 'Refund policy?',
    createdAt: 1,
    clientId: 'local-mcp',
    clientLabel: 'Local /mcp',
    clientProtocol: 'MCP',
    mode: 'local',
    modelLabel: 'Nektar Local Recall',
    scope: 'all',
    grounded: true,
    verdict: 'green',
    answer: 'Customer #4821 approved for $500 refund.',
    refLinkedAnswer: '[Customer #4821 approved for $500 refund][1]\n\n[1]: /verify#nektarr1.tok',
    receiptToken: 'nektarr1.tok',
    verifyUrl: '/verify#nektarr1.tok'
  }
  const md = buildCliMarkdownPreview(groundedTurn)
  assert.match(md, /\[Customer #4821 approved for \$500 refund\]\[1\]/)
  assert.match(md, /receipt: nektarr1\.tok/)

  const ungroundedTurn: PlaygroundTurn = { ...groundedTurn, grounded: false, receiptToken: undefined, refLinkedAnswer: undefined, answer: 'No saved memory matched.' }
  assert.match(buildCliMarkdownPreview(ungroundedTurn), /Ungrounded — no receipt issued/)
})

test('buildMcpToolPresets respects discovered tool list', () => {
  const memOnly = buildMcpToolPresets(['remember', 'recall', 'groundedAnswer', 'verify', 'memory'])
  assert.ok(memOnly.some((p) => p.tool === 'recall'))
  assert.ok(!memOnly.some((p) => p.tool === 'node'))

  const full = buildMcpToolPresets(['remember', 'recall', 'groundedAnswer', 'verify', 'memory', 'node', 'network'])
  assert.ok(full.some((p) => p.tool === 'node'))
  assert.ok(full.some((p) => p.tool === 'network'))
})
