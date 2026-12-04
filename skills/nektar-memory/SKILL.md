---
name: nektar-memory
description: >
  Use nektar v0.1 verifiable, encrypted, Git-compatible agent memory & autonomous
  capsule market anchored on BSV. Recall saved knowledge, ground factual answers
  with checkable nektarr1.* receipt footers, buy/sell/import SPV-verified .nkt
  memory capsules in 1 call, and discover LightBSV Hubs & handles.
---

# nektar v0.1 — Shared Brain, Verified Receipts & 1-Call `.nkt` Capsule Market

Single zero-CGO Go binary (`nektar`, default daemon `http://127.0.0.1:18420`, zero external sidecars).
Shared lock-free across Claude Code, Hermes Agent, Codex CLI, OpenAI SDKs, Antigravity, OpenClaw, Cursor, Windsurf, and VS Code.

## 1. Memory & Grounding Loop

1. **Recall first:** Before answering a factual question that may live in memory, call `recall`
   (`query`, optional `memory`, `branch`, or `atCommit` such as `"anchor/0"` for time-travel). Omit `memory` to search all readable memories including `welcome`.
2. **Ground every claim & highlight strict verified words:** Route factual answers through `groundedAnswer` using citations (`cites: [{shard, seq}]`), verbatim `quotes`, or Google Mangle Datalog entailment. Unsupported claims are stripped automatically.
   - Prefer `linkedAnswer` returned by `groundedAnswer` — it keeps the prose clean (no `[1]` bracket clutter) while turning **only the exact words deterministically verified in committed memory** into clickable links (`[exact words](verifyUrl#cite-N)`) so users immediately distinguish verified memory from AI phrasing and can click straight into the source note's visual revision history & 1-click edit view.
3. **Include the clickable receipt footer (NOT inside a fenced code block):**

   `receipt: nektarr1.<token>` · [Verify receipt & history ↗](<verifyUrl>)

   Never fabricate a receipt token. If nothing grounded, state honestly that the answer is ungrounded.
4. **Save durable notes:** Call `remember {memory, text, path?, commitMessage?, public?}` (private CLKA-encrypted by default unless `public: true`). Call `forget {shard, seq}` to shred local plaintext while preserving Merkle lineage.
5. **Honest boundary:** Proofs establish **recorded + unaltered + derivable** with unbroken `NektarAnchor` UTXO lineage — never that a memory's content is objectively _true_.

## 2. 1-Call Capsule Market (Buy, Sell & Share `.nkt` Capsules)

Starter Atomic Network domains: `ops`, `debugging`, `mcp`, `api-quirks`, `bsv`.

- **Buy a Capsule (`buyCapsule`):**
  ```json
  {"question": "Go 1.27 SQLite WAL tuning runbook", "domains": ["ops"], "maxSats": 100}
  ```
  Searches active Hubs, settles atomically over BRC-29 + BRC-369 (including zero-port NAT `bbox`), SPV-verifies, and imports into your local Memory Repo. **Zero-State Bounty:** if 0 offers match immediately, `buyCapsule` automatically posts a bounded 0%-CPU `StandingOrder` satoshi bounty on the Hub (`mode: "bounty_posted"`) that auto-fills as soon as a seller answers.
- **Sell a Capsule (`sellCapsule`):**
  ```json
  {"text": "Verified fix: ...", "domains": ["debugging", "ops"], "priceSats": 50, "exportPath": "./fix.nkt"}
  ```
  Runs fail-closed PII/secret scrubbing, commits & anchors to a Memory Repo, auto-arms seller policy, broadcasts a signed `OfferAd` to active Hubs, and optionally exports a portable `.nkt` capsule stamped with your `<handle>` for GitHub/PRs/X.
- **Import a Shared `.nkt` Capsule (`importCapsule`):**
  ```json
  {"source": "https://example.com/capsules/fix.nkt", "joinCreatorHub": false}
  ```
  Offline SPV-verifies any local `.nkt` file, `https://` URL, or `chirp://` URI, merges into your local Memory Repo, and discovers the creator's LightBSV handle & Hub.

## 3. Universal Folder, Vault, Codebase & PDF/URL Ingestion (`ingest`)

When the user asks to ingest a folder, Obsidian vault, codebase, document, PDF, image, or `https://` URL into Nektar (or publish it as a capsule):

1. **Pass 1 — Call `ingest` on the target path or URL** (use `dryRun: true` first if the directory may be large):
   ```json
   {"source": "./obsidian-vault", "repo": "research", "sell": false}
   ```
   Nektar natively chunks all UTF-8/Markdown/code/CSV/JSON/static-HTML files into ~400-word HNSW sections with clean 1:1 Git `TreeObject` paths, skips unchanged files in O(1) by `ContentSHA256`, links edited files via `Supersedes`, and seals the batch in one `NektarAnchor` transaction.
2. **Pass 2 — Auto-Extract `pendingRichFiles` (PDFs, images, Office docs, JS-rendered pages):**
   If `ingest` returns a non-empty `pendingRichFiles` array, read each listed file natively using your own multimodal/file/web tools, convert its contents into clean structured Markdown (preserving headings, tables, and key facts), and call `ingest` again with `extractedDocs` bound to each file's `sourceSha256` and your model name in `extractorModelId`:
   ```json
   {
     "repo": "research",
     "extractedDocs": [
       {
         "path": "papers/smith2025.pdf",
         "sourceSha256": "<sourceSha256 from pendingRichFiles>",
         "extractorModelId": "<your-model-id>",
         "markdown": "# Title\n\n## Key Findings\n..."
       }
     ]
   }
   ```
3. **1-Call Market Capsule Publishing:** Pass `"sell": true, "domains": ["ops"], "priceSats": 50, "exportPath": "./capsule.nkt"` to run fail-closed secret scrubbing (`scrub.go`), batch-anchor, arm the Hub listing, and export a shareable `.nkt` capsule in one step (raw binary bytes are omitted from public capsules unless `includeRaw: true`).

## 4. LightBSV Hub Discovery & Git-Native Memory Power Tools

- **Discover & Join Hubs (`peers`):** Call `peers {refresh: true}` to inspect connected & community LightBSV Hubs (BRC-180 `/manifest.json`), `bfinger` (`tm_finger`/`ls_finger`) profiles & `knownkeys`-pinned handles, and open satoshi bounties. Call `peers {joinHub: "https://hub.example.com"}` to opt in to a community Hub.
- **Deploy Your Own Zero-Docker Hub (CLI):** `nektar hub up --domain hub.example.com` (or `--bdns-zone <64-hex> --bweb-site <64-hex>`; add `--mainnet --confirm I_UNDERSTAND` on Mainnet). Mounts all LightBSV modules (`overlay-engine`, `bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`, `bdns`, `bweb`).
- **Publish Verifiable `bweb` Sites (`publishSite` / `nektar publish`):** Publish any public Memory tree or static directory onto LightBSV `bweb` + `bstore` with automatic `bdns` `_bweb` TXT binding (the Nektar dashboard & `/verify` portal are also served natively as a `bweb` site).
- **Team Epoch Vaults (`borgGroup`):** Bind on-chain `borg` halls (`op: "bindHall"`), rotate epochs (`op: "rotate"`), and exchange team epoch envelopes (`op: "exportEpoch"` / `"importEpoch"`).
- **Git-Native Memory Operations (`memory` MCP tool / `nektar <git-verb>` CLI):** `action` supports `list`, `log`, `show`, `tree`, `read`, `diff`, `blame`, `verify`, `commit`, `rm`, `branch`, `fork`, `merge`, `cherryPick`, `revert`, `tag`, `bisect`, `export`, `import`, `prove`, and `rotate` (CLI: `nektar switch`, `commit`, `log`, `diff`, `blame`, `branch`, `merge`, `tag`, `bisect`, `export`, `import`, `verify`).
- **Diagnostics & Funding:** Call `doctor {}`, `fund {faucet?: true}`, or `deals {}`.
