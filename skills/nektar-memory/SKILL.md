---
name: nektar-memory
description: >
  Use nektar v0.1 verifiable, encrypted, Git-compatible agent memory, Pay-Per-Call
  WebAssembly Boxes, SEP-1865 interactive MCP Apps (ui://), and autonomous
  capsule market anchored on BSV. Recall saved knowledge, ground factual answers
  with checkable nektarr1.* receipt footers, buy/sell/import SPV-verified .nkt
  capsules in 1 call, and switch hermetically between Testnet (:18430) & Mainnet (:18420).
---

# nektar v0.1 — Shared Brain, 10 MECE MCP Tools, SEP-1865 Apps & `.nkt` Market

Single zero-CGO Go binary (`nektar`, deterministic dual-ports: **Testnet `:18430`** in `~/.nektar/test` and **Mainnet `:18420`** in `~/.nektar/main`, zero external sidecars).
Shared lock-free across Claude Code, Hermes Agent, Codex CLI, OpenAI SDKs, Antigravity, Open WebUI, Postman, Roo Code, OpenClaw, Cursor, Windsurf, and VS Code.

## 0. Lean 10-Tool MECE MCP Surface & SEP-1865 Interactive Apps (`ui://`)

Default `agent` MCP profile exposes **10 MECE tools** (`operator` adds `security` and `publishSite` = 12 total):

- **Core Grounding:** `recall`, `remember`, `groundedAnswer`, `verify`
- **Knowledge & Schema:** `memory`, `ontology`
- **Economy & Compute:** `market`, `box`
- **Network & Node:** `network`, `node`

Interactive SEP-1865 MCP Apps (`text/html;profile=mcp-app`):
1. `ui://nektar/provenance-inspector` (bound to `recall`, `groundedAnswer`, `verify`) — verified-word highlighting, Mangle proof tree, Memory → WASM Box → Receipt DAG, word diff, `PrivateMode` ZK badge, and 1-click Supersede + Contradict.
2. `ui://nektar/wallet-switchboard` (bound to `node`) — 1-click Testnet ↔ Mainnet switchboard, live sats & 64-slot Fuel UTXO pool, QR code, SpendGuard sliders, Approve/Deny queue, KILL switch, and Testnet faucet.
3. `ui://nektar/market-explorer` (bound to `market`, `box`, `network`) — 0-sat Hub offer ranking with SPV trust badges, autonomous Standing Orders, atomic multi-payee split preview, and 1-click WASM Box test runner.

## 1. Memory & Grounding Loop

1. **Recall first:** Call `recall {query, memory?, branch?, atCommit?, lineageSeq?, proveZk?}` before answering factual questions that may live in memory. Omit `memory` to search all readable memories including `welcome`; pass `atCommit: "anchor/0"` for time-travel recall.
2. **Ground every claim & highlight strict verified words:** Route factual answers through `groundedAnswer` using citations (`cites: [{shard, seq}]`), verbatim `quotes`, or Google Mangle Datalog entailment. Unsupported claims are stripped automatically.
   - Prefer `linkedAnswer` returned by `groundedAnswer` — it turns **only the exact words deterministically verified in committed memory** into clickable links (`[exact words](verifyUrl#cite-N)`).
3. **Include the clickable receipt footer (NOT inside a fenced code block):**

   `receipt: nektarr1.<token>` · [Verify receipt & history ↗](<verifyUrl>)

   Never fabricate a receipt token. If nothing grounded, state honestly that the answer is ungrounded.
4. **Save & verify:** Call `remember {memory, text, path?, commitMessage?, public?}` (private CLKA-encrypted by default unless `public: true`). Call `verify {token}` to verify either a `nektarr1.*` Memory Receipt or a `nektarx1.*` Box Receipt.
5. **Manage repos & ingest:** Call `memory {action: "list"|"log"|"show"|"diff"|"branch"|"merge"|"tag"|"revert"|"anchor"|"forget"|"export"|"import"|"ingest"|"watch"|"unwatch"}`.
   - For folders/vaults/URLs with rich files, pass `action: "ingest"` (`dryRun: true` first if large), then extract any `pendingRichFiles` natively and call `memory {action: "ingest", extractedDocs: [...]}` bound to `sourceSha256`.
6. **Honest boundary:** Proofs establish **recorded + unaltered + derivable** with unbroken `NektarAnchor` UTXO lineage — never that a memory's content is objectively _true_, and model identity is _declared_, not zkML-proven.

## 2. 1-Call Capsule Market & Pay-Per-Call WASM Boxes

Starter Atomic Network domains: `ops`, `debugging`, `mcp`, `api-quirks`, `bsv`.

- **Search & Buy a Capsule (`market`):**
  ```json
  {"action": "search", "domains": ["ops"], "query": "Go 1.27 SQLite WAL"}
  {"action": "buy", "question": "Go 1.27 SQLite WAL tuning runbook", "domains": ["ops"], "maxSats": 100}
  ```
  Previews offers at 0 sats (`search`), settles atomically over BRC-29 + BRC-369, SPV-verifies, and 3-way merges into your local Memory (or posts a 0%-CPU `StandingOrder` bounty if 0 offers match yet). Manage standing orders with `market {action: "watch", ...}` and inspect history with `market {action: "deals"}`.
- **Sell a Capsule (`market`):**
  ```json
  {"action": "sell", "text": "Verified fix: ...", "domains": ["debugging", "ops"], "priceSats": 50}
  ```
- **Publish, Call & Pipeline WASM Boxes (`box`):**
  - `box {action: "list"}` — discover local & Hub-indexed pay-per-call WASM Boxes
  - `box {action: "publish", ...}` — seal deterministic WASM blackboxes with JSON Schema / Go-RE2 contracts & optional `royaltySplits`
  - `box {action: "call", name: "my-box", input: "{...}"}` — auto-routes local vs remote HTTP 402 / NAT relay and verifies `nektarx1.*` Box Receipts
  - `box {action: "pipeline", query: "...", box: "my-box"}` — chains hybrid recall into a WASM Box and emits a composite `nektarr1.*` receipt

## 3. Hubs, Handles, Diagnostics & 13-Command MECE CLI

- **Hubs & Handles (`network`):** Call `network {action: "peers", joinHub?: "https://..."}` or `network {action: "handle", handleAction: "claim"|"resolve"|"show", ...}`.
- **Node, Wallet & Diagnostics (`node`):** Call `node {action: "status"|"doctor"|"fund"|"wallet"}` (pass `faucet: true` with `action: "fund"` on Testnet).
- **13-Command MECE CLI:** `nektar {up, down, status, doctor, mem, market, box, verify, hub, wallet, handle, dock, ops}` (run `nektar --help` or `nektar <cmd> --help`; legacy shortcuts like `nektar mcp`, `nektar recall`, `nektar buy`, `nektar sell` remain supported).
- **Multilingual Neural Semantic Recall:** `nektar mem embed setup` auto-detects local Ollama (`bge-m3` → `nomic-embed-text`), LM Studio, or llama.cpp with private-safe AES-256-GCM vector storage at rest.
