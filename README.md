<p align="center">
  <a href="https://nektar.run">
    <img src="logo.svg" width="96" alt="Nektar logo" />
  </a>
</p>

<h1 align="center">nektar</h1>

<p align="center">
  <strong>Provable memory for AI agents — prove to customers and auditors what your agent knew and cited at time <em>T</em>, in one static zero-CGO Go binary.</strong>
</p>

<p align="center">
  <a href="https://github.com/kryptokrates/nektar/actions/workflows/ci.yml"><img src="https://github.com/kryptokrates/nektar/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%20Zero--CGO-00ADD8?logo=go&logoColor=white" alt="Go 1.27 Zero-CGO" />
  <img src="https://img.shields.io/badge/Single%20Binary-Zero%20Docker-f7991b" alt="Single Binary Zero Docker" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-green" alt="MIT License" /></a>
  <a href="https://nektar.run/docs/"><img src="https://img.shields.io/badge/Docs-nektar.run-221e1d" alt="nektar.run/docs" /></a>
</p>

<p align="center">
  <a href="#why-nektar">Why Nektar</a> &middot;
  <a href="#5-minute-quickstart">5-Minute Quickstart</a> &middot;
  <a href="#security-custody--audit-status">Security &amp; Custody</a> &middot;
  <a href="#connect-your-agent-mcp--proxy">MCP Config</a> &middot;
  <a href="#benchmarks">Benchmarks</a> &middot;
  <a href="#documentation">Docs</a>
</p>

---

## Why Nektar

If you build or operate support, ops, finance, or compliance-adjacent AI agents, markdown files and vector databases cannot answer a simple audit question when a decision is disputed: **"What exact record did your agent rely on at that moment, and has anyone edited it since?"**

Nektar is a single local Go daemon (`127.0.0.1:18420`, zero Docker, zero Node.js, zero cloud account) built around one verifiable loop:

```text
remember (0.47 ms)  ──►  anchor (20s Merkle batch)  ──►  prove (.receipt.json)  ──►  verify (0.041 ms offline)
```

```text
┌────────────────────────────────────────────────────────────────────────────┐
│ ✓ OK · Verified & unaltered                  1 memory · Sealed #894124     │
├────────────────────────────────────────────────────────────────────────────┤
│ Customer #4821 approved for $500 refund under enterprise SLA policy v2.3.  │
│ ═══════════════════════════════════════       ══════════════════════════   │
│   └─ cited source: refund-policy #2 · Merkle root 9f4e2a18…c71b            │
│                                                                            │
│ receipt: nektarr1.9f4e2a18c71b…   ·   Try live offline verifier: /verify   │
│ Proofs establish recorded, unaltered, and derivable — never objective truth│
└────────────────────────────────────────────────────────────────────────────┘
```

### Why Not Just Postgres, Git, or Mem0?

| Approach | What happens in a dispute or audit | With Nektar |
|---|---|---|
| **Postgres / Vector DB / Mem0** | The operator controls the database and can silently edit or delete past records after an incident. | Dirty memories batch into a double-SHA-256 Merkle root anchored on-chain every 20s; altering 1 byte breaks verification. |
| **Plain Git repo / Markdown** | Local history and timestamps can be rewritten (`git rebase`) with no external timestamp witness. | Git-native branches, diffs, and blame bound to public PoW block headers and verifiable offline via `.receipt.json`. |
| **LLM chat logs / RAG traces** | Answers blend recalled facts with hallucinated prose; auditors must trust your SaaS dashboard. | `groundedAnswer` strips unsupported claims and emits a self-contained receipt verifiable offline with zero trust in your server. |

Try a live sample proof (and test 1-byte tamper detection in your browser with zero install) at **[nektar.run/verify](https://nektar.run/verify)**.

---

## 5-Minute Quickstart

### 1. Install the Single Binary

**macOS &amp; Linux:**
```sh
curl -fsSL https://nektar.run/install.sh | sh
```

**Windows (PowerShell):**
```powershell
irm https://nektar.run/install.ps1 | iex
```

**From Go 1.27+ source (or verify SHA-256 checksums on [GitHub Releases](https://github.com/kryptokrates/nektar/releases) instead of piping to `sh`):**
```sh
go install github.com/kryptokrates/nektar/cmd/nektar@latest
```

### 2. Start the Memory Daemon (Follows BSV Wallet · Mainnet Default)

```sh
nektar serve
```

Starts on `http://127.0.0.1:18420` (`~/.nektar/main`) — or automatically matches your running BSV Desktop wallet network (`main` or `testnet`) — with local Memories, recall, and signed Receipts working free at **0 sats**, plus a 20-second batch-anchor loop. *(If you used `install.sh` or `install.ps1`, the installer already started the background daemon via `nektar up` — skip straight to Step 3, or pass `--no-up` to install the binary only. Want a free faucet-fueled Testnet sandbox instead? Run `nektar up --testnet` or `nektar serve --testnet` on `:18430`.)*

### 3. Record, Prove &amp; Verify (Zero-Trust Third-Party Demo)

```sh
# 1. Store a memory (single quotes prevent shell $500 expansion in bash/zsh/PowerShell)
nektar remember 'Customer #4821 approved for $500 refund under policy v2.3'

# 2. Anchor (if not yet batch-anchored) and export a standalone proof file
#    Fails closed listing candidates if >1 memories match
nektar prove "Customer #4821" -o receipt.json

# 3. Hand receipt.json to anyone — verifies standalone with zero SQLite / zero daemon
nektar verify receipt.json
```

*(Testing completely offline without funding? Start with `nektar serve -network memory`, or pass `--allow-unanchored` to `nektar prove` and verify drafts with `nektar verify --offline-structural receipt.json`. For strict production audits, pin the target network with `nektar verify -network main receipt.json`.)*

---

## Security, Custody &amp; Audit Status

Nektar is explicit about key custody, spending boundaries, and what is ready for production vs. experimental:

- **Recommended Custody (`--wallet client`):** Connect a non-custodial **BRC-100 Desktop Wallet** over loopback (`http://127.0.0.1:3321`) so raw private keys never live inside the daemon or dashboard UI; Nektar automatically matches your wallet's network. The embedded SQLite wallet (`--wallet embedded`, default) is convenient for low-balance agents and local development, not high-value custody.
- **Strict Network Isolation &amp; SpendGuard:** Mainnet (`~/.nektar/main`, `:18420`) and Testnet (`~/.nektar/test`, `:18430`) are strictly isolated via per-directory `NETWORK` sentinels and guarded by fail-closed `SpendGuard` per-tx/daily caps. Run `nektar doctor --mainnet --strict` before funding a production node (see [docs/OPERATIONS.md](docs/OPERATIONS.md) and [docs/MAINNET-CANARY.md](docs/MAINNET-CANARY.md)).
- **Binary Verification:** Every release publishes SHA-256 `checksums.txt` on GitHub Releases, or you can compile directly from source with zero CGO (`go build ./cmd/nektar`).
- **Audit Scope &amp; Experimental ZK:** Core Memory VCS, Merkle batch anchoring, offline `.receipt.json` SPV verification, Capsule Market, WASM Boxes, and Overlay Hubs are built-in and enabled by default. **Gear 1 (BN254 PLONK)** and **Gear 2 (BN254 Groth16)** zero-knowledge proving and covenants are **experimental and disabled by default** (opt in via `--enable-zk`, `NEKTAR_ENABLE_ZK=1`, or Settings in the Dashboard); external cryptographic audits remain pending and Mainnet production ZK stays blocked. Keep SpendGuard caps tight on Mainnet.

---

## Connect Your Agent (MCP &amp; Proxy)

Point any MCP client at `http://127.0.0.1:18420/mcp` (or `:18430/mcp` on `--testnet`, or run `nektar dock` to auto-configure Claude Code, Claude Desktop, Cursor, Codex CLI, VS Code, Antigravity, Windsurf, GitHub Copilot CLI, OpenBot, Hermes Agent, OpenClaw, and more non-destructively):

```json
{
  "mcpServers": {
    "nektar": {
      "type": "http",
      "url": "http://127.0.0.1:18420/mcp"
    }
  }
}
```

*(For stdio clients, use `"command": "nektar", "args": ["mcp"]` — it auto-bridges to your running daemon with zero SQLite lock contention. When daemon auth is enabled — e.g. on Mainnet or non-loopback binds — pass `Authorization: Bearer <token>` from `<data-dir>/http-token`, or let `nektar dock` configure it automatically.)*

**Check live connections &amp; native/team install paths:**
- **`nektar dock status`** — Shows honest per-app state (`live`, `restart app`, `configured`, `skill only`, or `needs repair`). Restart GUI/IDE apps marked `restart app` so they load the new MCP config.
- **Team / Git repo (`nektar dock --project`)** — Commits portable `.mcp.json`, `.agents/skills/nektar-memory/SKILL.md`, and `.cursor/rules/nektar-memory.mdc` into your repository.
- **Zero-patching native installs** — Claude Code (`/plugin marketplace add kryptokrates/nektar` → `/plugin install nektar`), Claude Desktop (`nektar-<os>-<arch>.mcpb` 1-click bundle from GitHub Releases), Gemini CLI (`gemini extensions install https://github.com/kryptokrates/nektar`), Cursor (`.cursor-plugin/`), and 35+ agents (`npx skills add kryptokrates/nektar`). See [docs/INTEGRATION.md](docs/INTEGRATION.md) for details.

### Default Surface (10 MCP Tools &middot; Full Market &amp; Memory)

By default, Nektar exposes the **10 `"agent"` MCP tools** covering provable memory, grounding, Capsule trading, WASM Boxes, and LightBSV discovery:

| MCP Tool | Purpose |
|---|---|
| `remember` | Commit a provenance-signed memory fragment (encrypted by default). |
| `recall` | Hybrid SQLite FTS5 BM25 + Google Mangle + Knowledge DAG + optional local `bge-m3` neural recall (with `atCommit: "anchor/<N>"` time-travel). |
| `groundedAnswer` | Check claims against cited fragments, strip unsupported statements, and mint a signed `nektarr1.*` receipt. |
| `verify` | Verify `nektarr1.*` tokens, SPV anchor chains, or export standalone `.receipt.json` bundles. |
| `memory` | Git-native branches, diffs, blame, `forget`, `.nkt` Capsule export/import, document `ingest`, and repo `watch`. |
| `ontology` | Manage domain TBox ontologies (`ont-*`), Bridge Shards, JevGraph extraction, edge review, and axioms. |
| `market` | Search Hubs, buy/sell scrubbed `.nkt` Capsules, manage Standing Orders, inspect deals, and read the NMU-1 ticker. |
| `box` | List, call, publish, or pipeline deterministic WASM Boxes returning signed `nektarx1.*` Box Receipts. |
| `network` | Discover peers &amp; BRC-180 Hubs, join/leave Hubs, or claim/resolve `<handle>@nektar.run` identities. |
| `node` | Inspect active network profile, wallet balance, SpendGuard limits, funding/faucet, approvals, and node diagnostics. |

**Default CLI (`nektar --help`):** `serve`, `up`, `down`, `dock`, `remember`, `recall`, `prove`, `verify`, `status`, `wallet` *(run `nektar help --all` for `ask`, Git VCS `mem`, `doctor`, `market`, `box`, `hub`, `handle`, and `ops`).*

**Using the OpenAI or Anthropic SDK directly (API-key SDKs &amp; headless agents only — do not export for OAuth CLIs like Claude Code/Codex/Cursor)?** Run `nektar dock openai` and set `OPENAI_BASE_URL=http://127.0.0.1:18420/v1/proxy/openai/v1` (or `ANTHROPIC_BASE_URL=http://127.0.0.1:18420/v1/proxy/anthropic`) for zero-code grounded SSE streaming.

**Non-custodial BSV Desktop Wallet?** Open BSV Desktop (`127.0.0.1:3321`) and start with `nektar up --wallet client` (Nektar automatically matches your wallet's network; run `nektar doctor --mainnet --strict` before funding a production node).

---

## Benchmarks &amp; Operational Footprint

### Real-World Deployment Metrics

| Metric | Measured Value |
|---|---|
| **Standalone `.receipt.json` proof size** | `~1.8 – 3.2 KB` (self-contained JSON: cited text, signature, Merkle path, block header) |
| **On-chain anchoring cost (20s Merkle batches)** | Fractions of a cent per `1,000` memories (1 transaction per batch, not per fragment) |
| **Offline init / full auto-dock + first receipt** | `< 3s` offline (`nektar up --offline`) &middot; `~25s` full install + dock + live receipt |
| **Binary &amp; idle memory footprint** | `27.4 MB` static binary &middot; `22.3 MB` RAM &middot; `1.07s` cold boot (zero Docker / Node) |

### Core Operation Latency

Measured on identical hardware (`Intel Core i7-9750H`, Windows amd64, Go 1.27 zero-CGO — full methodology in [BENCHMARKS.md](BENCHMARKS.md)):

| Operation | Legacy TypeScript | **Nektar v0.1 (Pure-Go)** | Speedup |
|---|---:|---:|---:|
| **Remember** (signed + SQLite search index) | `3.470 ms/op` | **`0.469 ms/op`** | **7.4×** |
| **Anchor append** (on-chain commitment + verify) | `55.622 ms/op` | **`10.188 ms/op`** | **5.5×** |
| **Offline Bitcoin proof check (SPV)** | `0.194 ms/op` | **`0.041 ms/op`** | **4.7×** |
| **Access-control check (AWS Cedar)** | `0.621 ms/op` | **`0.00175 ms/op`** | **355×** |

---

## Market, WASM Boxes &amp; Discovery Hubs

Multi-agent peer trading, pay-per-call WebAssembly Boxes, and LightBSV Overlay Hubs are built into the single binary and enabled by default:

- **Capsule Market (`nektar market`):** Fail-closed PII/secret scrubbing, `.nkt` Capsule offers, standing bounties, and atomic settlement.
- **Pay-Per-Call WASM Boxes (`nektar box`):** Deterministic `wazero` WebAssembly sandboxes with pre-pay JSON Schema validation and `nektarx1.*` execution receipts.
- **Discovery Hubs (`nektar hub`):** Bare-origin LightBSV overlay hosts for peer discovery and NAT relay.

*(Pass `NEKTAR_TOOL_PROFILE=memory` or `--enable-market=false` if you ever want to restrict a node to the 5-tool memory-only subset.)*

---

## Documentation

| Guide | Contents |
|---|---|
| [docs/INTEGRATION.md](docs/INTEGRATION.md) | MCP configs (Claude Code, Cursor, Codex, VS Code, Hermes), OpenAI/Anthropic proxy, and `POST /v1/verify/bundle`. |
| [docs/PROOFS.md](docs/PROOFS.md) | Cryptographic guarantees vs. explicit non-proofs for every primitive. |
| [docs/OPERATIONS.md](docs/OPERATIONS.md) &middot; [docs/MAINNET-CANARY.md](docs/MAINNET-CANARY.md) | Daemon operations, custody, backups, kill switch, and Mainnet canary checklist. |
| [docs/README.md](docs/README.md) | Full technical index ([THREAT-MODEL.md](docs/THREAT-MODEL.md), [ENVIRONMENT.md](docs/ENVIRONMENT.md), [ARCHITECTURE.md](docs/ARCHITECTURE.md)). |
| [nektar.run/docs/](https://nektar.run/docs/) &middot; [nektar.run/llms.txt](https://nektar.run/llms.txt) | Interactive CLI/MCP handbook and single-file LLM bootstrap manual ([AGENTS.md](AGENTS.md)). |

---

## Honest Rule

> **Proofs establish recorded + unaltered + derivable — never objective truth.**

Receipts and offline Bitcoin SPV proofs verify cryptographic origin, integrity, grounding against cited records, and consensus block-time anchoring. They never prove that an author's statement is true in the real world, and the AI model identifier is _declared_, not zkML-proven.

<p align="center">
  MIT License &middot; <a href="https://nektar.run">nektar.run</a> &middot; <a href="https://x.com/nektardotrun">@nektardotrun</a>
</p>
