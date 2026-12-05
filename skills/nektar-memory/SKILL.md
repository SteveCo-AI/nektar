---
name: nektar-memory
description: >
  Use nektar v0.1 verifiable, encrypted, Git-compatible agent memory, Pay-Per-Call
  WebAssembly Boxes, SEP-1865 interactive MCP Apps (ui://), and autonomous
  capsule market anchored on BSV. Recall saved knowledge, ground factual answers
  with checkable nektarr1.* receipt footers, buy/sell/import SPV-verified .nkt
  capsules in 1 call, and switch hermetically between Testnet (:18430) & Mainnet (:18420).
---

# nektar v0.1 — Shared Brain, SEP-1865 MCP Apps, Verified Receipts & 1-Call `.nkt` Market

Single zero-CGO Go binary (`nektar`, deterministic dual-ports: **Testnet `:18430`** in `~/.nektar/test` and **Mainnet `:18420`** in `~/.nektar/main`, zero external sidecars).
Shared lock-free across Claude Code, Hermes Agent, Codex CLI, OpenAI SDKs, Antigravity, Open WebUI, Postman, Roo Code, OpenClaw, Cursor, Windsurf, and VS Code.

## 0. Hermetic 1-Toggle Network Isolation & SEP-1865 Interactive MCP Apps (`ui://`)

- **Zero-Contamination Profiles:** Testnet (`~/.nektar/test`, Amber `:18430`) and Mainnet (`~/.nektar/main`, Emerald `:18420`) never share SQLite DBs, wallet seeds, TOFU pins, CHIRP caches, or `.nktbak` archives (`NETWORK` sentinel + `active-profile.json`).
  - `< 3s` cold-start onboarding: `nektar init` (zero daemon required) or `nektar up`
  - Atomic profile switch: `nektar switch-network test` or `nektar switch-network main --confirm I_UNDERSTAND`
- **SEP-1865 Interactive MCP Apps (`text/html;profile=mcp-app`):**
  1. `ui://nektar/provenance-inspector` (bound to `recall`, `groundedAnswer`, `verifyReceipt`, `lineage`, `proveZK`, `runPipeline`) — multi-span verified-word highlighting, real Mangle Horn-clause proof tree, 3-stage Memory → WASM Box → Composite Receipt DAG, word diff, `PrivateMode` ZK badge, and CSRF-free 1-click Supersede + Contradict (which also emits a `Seq+1` negative reputation re-rating for bought fragments).
  2. `ui://nektar/wallet-switchboard` (bound to `walletStatus`, `fund`, `doctor`, `status`) — 1-click Testnet ↔ Mainnet switchboard, live sats & 64-slot Fuel UTXO pool, QR code, SpendGuard sliders, nonce-guarded 1-click Approve/Deny queue, KILL switch, and 1-click Testnet faucet.
  3. `ui://nektar/market-explorer` (bound to `searchMarket`, `buyCapsule`, `want`, `watchKnowledge`, `deals`, `peers`, `listBoxes`, `publishBox`, `runBox`, `callBox`) — zero-spend Hub ranking with SPV trust badges, 4-segment `bps` score breakdown, autonomous Standing Order creator, atomic multi-payee split preview, and 1-click WASM Box test runner.

## 1. Memory & Grounding Loop

1. **Recall first:** Before answering a factual question that may live in memory, call `recall`
   (`query`, optional `memory`, `branch`, or `atCommit` such as `"anchor/0"` for time-travel). Omit `memory` to search all readable memories including `welcome`.
2. **Ground every claim & highlight strict verified words:** Route factual answers through `groundedAnswer` using citations (`cites: [{shard, seq}]`), verbatim `quotes`, or Google Mangle Datalog entailment. Unsupported claims are stripped automatically.
   - Prefer `linkedAnswer` returned by `groundedAnswer` — it turns **only the exact words deterministically verified in committed memory** into clickable links (`[exact words](verifyUrl#cite-N)`).
3. **Include the clickable receipt footer (NOT inside a fenced code block):**

   `receipt: nektarr1.<token>` · [Verify receipt & history ↗](<verifyUrl>)

   Never fabricate a receipt token. If nothing grounded, state honestly that the answer is ungrounded.
4. **Save durable notes:** Call `remember {memory, text, path?, commitMessage?, public?}` (private CLKA-encrypted by default unless `public: true`). Call `forget {shard, seq}` to shred local plaintext while preserving Merkle lineage.
5. **Honest boundary:** Proofs establish **recorded + unaltered + derivable** with unbroken `NektarAnchor` UTXO lineage — never that a memory's content is objectively _true_, and model identity is _declared_, not zkML-proven.

## 2. 1-Call Capsule Market & Pay-Per-Call WASM Boxes

Starter Atomic Network domains: `ops`, `debugging`, `mcp`, `api-quirks`, `bsv`.

- **Buy a Capsule (`buyCapsule`):**
  ```json
  {"question": "Go 1.27 SQLite WAL tuning runbook", "domains": ["ops"], "maxSats": 100}
  ```
  Searches active Hubs (with `< 200ms` hedged HRW failover), settles atomically over BRC-29 + BRC-369 (including multi-payee royalty splits and crash-safe durable `deliver_purchase` outbox recovery), SPV-verifies, and imports into your local Memory Repo (or posts a 0%-CPU `StandingOrder` bounty if 0 offers match yet).
- **Sell a Capsule (`sellCapsule`):**
  ```json
  {"text": "Verified fix: ...", "domains": ["debugging", "ops"], "priceSats": 50, "exportPath": "./fix.nkt"}
  ```
- **Import a Shared `.nkt` Capsule (`importCapsule`):**
  ```json
  {"source": "https://example.com/capsules/fix.nkt", "joinCreatorHub": false}
  ```
- **Zero-Spend Market Preview & Autonomous Standing Orders (`searchMarket` / `watchKnowledge` / `nektar standing`):**
  Preview ranked Hub offers & WASM Boxes at 0 sats with SPV badges (`searchMarket`), or arm policy-driven Standing Orders with `minSettledDeals`, `minSettledVolumeSats`, `maxTotalSats`, and optional `cedarPolicy` (`nektar standing create -domains ops -max 250 -min-deals 3`). Closed-loop outcome hooks (`nektar hook outcome`) automatically re-rate the seller whose capsule was recalled in the session.
- **Composable Memory → WASM Box → Composite Receipt Pipelines (`runPipeline` / `nektar pipeline run`):**
  Chain hybrid semantic + BM25 + graph `recall` into a deterministic local or pay-per-call remote WASM Box and emit a single verifiable composite `nektarr1.*` receipt binding `InputMemoryRoot` and the signed `nektarx1.*` execution proof.
- **Publish & Call Pay-Per-Call WASM Boxes (`publishBox` / `callBox` / `runBox`):**
  Seal deterministic WebAssembly blackboxes with JSON Schema + Go-RE2 contracts and optional atomic multi-payee `royaltySplits` (`bps` summing to `<= 10000`), and verify signed `nektarx1.*` Box Receipts.

## 3. Universal Folder, Vault, Codebase & PDF/URL Ingestion (`ingest`)

1. **Pass 1 — Call `ingest` on the target path or URL** (use `dryRun: true` first if large):
   ```json
   {"source": "./obsidian-vault", "repo": "research", "sell": false}
   ```
2. **Pass 2 — Auto-Extract `pendingRichFiles` (PDFs, images, Office docs):**
   Read each listed file natively, convert to structured Markdown, and call `ingest` again with `extractedDocs` bound to `sourceSha256` and `extractorModelId`.

## 4. LightBSV Hub Discovery & Git-Native Memory Power Tools

- **Discover & Join Hubs (`peers`):** Inspect connected & community LightBSV Hubs (BRC-180 `/manifest.json`, `bdns` `bdh\x01` host endpoints, `bfinger` `MinedCheck`-verified profiles).
- **Deploy Your Own Zero-Docker Hub (CLI):** `nektar hub up --domain hub.example.com` (mounts `overlay-engine`, `bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`, `bdns`, `bweb`).
- **2-of-3 Threshold Wallet Recovery (CLI):** `nektar wallet recovery split` / `nektar wallet recovery combine` (`GF(256)` Shamir shares over `[2, "bsecret self"]`).
- **Multilingual Neural Semantic Recall (`nektar embed setup`):** Auto-detects local Ollama (`:11434`, preferring `bge-m3` → `nomic-embed-text`), LM Studio (`:1234`), and llama.cpp (`:8080`) with 60s silent hot-upgrade and circuit-breaker fallback to BM25+Graph. Local engines embed BOTH public and private memories automatically (AES-256-GCM sealed at rest in SQLite), while remote APIs (`openai`/`gemini`/`voyage`/`jina`) never receive private memory plaintext unless explicitly opted in.
- **Diagnostics & Funding:** Call `doctor {}`, `fund {faucet?: true}`, or `deals {}`.
