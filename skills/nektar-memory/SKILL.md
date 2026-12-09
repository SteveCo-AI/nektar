---
name: nektar-memory
description: >
  Use nektar provable, encrypted, Git-versioned agent memory anchored on BSV.
  Recall saved knowledge, route factual answers through groundedAnswer with
  checkable nektarr1.* receipt footers, export standalone offline-verifiable
  .receipt.json bundles, trade .nkt capsules, or call pay-per-call WASM Boxes.
---

# nektar — Provable Agent Memory (`remember → anchor → prove → verify`)

Single zero-CGO Go binary (`nektar`, follows your running BSV Desktop wallet or defaults to **Mainnet `:18420`** in `~/.nektar/main`; pass `--testnet` for isolated **Testnet `:18430`** in `~/.nektar/test`).
Shared lock-free across Claude Code, Claude Desktop, Codex CLI, Hermes Agent, Cursor, Windsurf, VS Code, Zed, Cline, Roo Code, Continue, OpenCode, Gemini CLI, Antigravity, GitHub Copilot CLI, OpenBot, OpenClaw, Goose, OpenAI/Anthropic SDKs, Open WebUI, and Postman.

## 1. MCP Tool Profiles

- **Default `"agent"` profile (10 tools — enabled by default):**
  - Core memory tools: `remember`, `recall`, `groundedAnswer`, `verify`, `memory`
  - Market, ontology & network tools: `ontology`, `market`, `box`, `network`, `node`
- **Memory-only subset (`NEKTAR_TOOL_PROFILE=memory`):** exposes only the 5 core memory tools.
- **Operator profile (`NEKTAR_TOOL_PROFILE=operator`):** adds `security` (and `publishSite` when configured).

## 2. Factual Memory & Grounding Loop

1. **Recall first:** Call `recall {query, memory?, branch?, atCommit?, lineageSeq?, proveZk?}` before answering factual questions that may live in memory. Omit `memory` to search all readable memories; pass `atCommit: "anchor/0"` for time-travel recall. *(Gear 1 PLONK and Gear 2 Groth16 ZK proving is **experimental and disabled by default**; opt in via `--enable-zk` or `NEKTAR_ENABLE_ZK=1`.)*
2. **Ground every factual claim:** Route factual answers through `groundedAnswer` citing verified fragments (`cites: [{shard, seq}]`), verbatim `quotes`, or Mangle Datalog entailment. Unsupported claims are stripped automatically.
   - **SEP-1865 MCP App hosts (`renderMode: "mcp-app"`):** the host renders the interactive `ui://nektar/grounded-answer` card with hover popovers.
   - **CLI / Markdown-only AI hosts (`renderMode: "cli-markdown"`, e.g. Claude Code, Codex CLI, Gemini CLI, OpenCode, Hermes):** output `refLinkedAnswer` (reference-style `[exact words][1]` + link definitions at the bottom) or `linkedAnswer` verbatim so terminal TUIs render verified phrases as underlined clickable links without inline URL clutter. Never emit raw ANSI escapes or link unverified phrasing.
3. **Include the receipt footer (never inside a fenced code block):**

   `receipt: nektarr1.<token>` · [Verify receipt & history ↗](<verifyUrl>)

   Never fabricate a receipt token. If nothing grounded, state honestly that the answer is ungrounded.
4. **Save & verify:** Call `remember {memory, text, path?, commitMessage?, public?}` (private CLKA-encrypted by default unless `public: true`; auto-anchored in 20s BSV batches). Call `verify {token}` to verify a `nektarr1.*` or `nektarx1.*` receipt, or `verify {action: "prove", memory, seq}` to export a standalone `.receipt.json` `AuditBundle`.
5. **Manage Git-versioned Memories & ingest:** Call `memory {action: "list"|"log"|"show"|"diff"|"branch"|"merge"|"tag"|"revert"|"anchor"|"forget"|"export"|"import"|"ingest"|"watch"|"unwatch"}`.
6. **Honest boundary:** Proofs establish **recorded + unaltered + derivable** with unbroken `NektarAnchor` UTXO lineage — never that a memory's content is objectively _true_, and model identity is _declared_, not zkML-proven.

## 3. Market, WASM Boxes & Network

Included by default in the 10-tool `"agent"` profile:

- **Capsule trading (`market`):** `search` (0-sat preview), `buy` (atomic BRC-29 + BRC-369 settlement + 3-way merge, or `StandingOrder` bounty), `sell` (fail-closed PII/secret scrub + anchor + OfferAd), `watch`, `deals`.
- **Pay-per-call WASM Boxes (`box`):** `list`, `publish`, `call` (`nektarx1.*` receipts), `pipeline`.
- **Hubs, Handles & Node (`network`, `node`):** `peers`, `handle`, `status`, `doctor`, `fund`, `wallet`.

## 4. Core CLI Commands

`nektar {serve, up, down, dock, remember, recall, prove, verify, status, wallet}` (`nektar help --all` for `mem`, `doctor`, `ops`, `market`, `box`, `hub`, `handle`).
