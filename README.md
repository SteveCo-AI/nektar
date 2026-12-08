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

Nektar is a single local Go daemon (`127.0.0.1:18430`, zero Docker, zero Node.js, zero cloud account) built around one verifiable loop:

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

### 2. Start the Memory Daemon (Testnet Default)

```sh
nektar serve
```

Starts in **Memory mode** on `http://127.0.0.1:18430` (`~/.nektar/test`), auto-fetches SPV-verified Testnet starter fuel on cold start (falling back cleanly to signed local memories if offline), and runs a 20-second batch-anchor loop. *(If you used `install.sh` or `install.ps1`, the installer already started the background daemon via `nektar up` — skip straight to Step 3, or pass `--no-up` to install the binary only.)*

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

*(Testing completely offline without Testnet starter fuel? Start with `nektar serve -network memory`, or pass `--allow-unanchored` to `nektar prove` and verify drafts with `nektar verify --offline-structural receipt.json`. For strict production audits, pin the target network with `nektar verify -network main receipt.json`.)*

---

## Security, Custody &amp; Audit Status

Nektar is explicit about key custody, spending boundaries, and what is ready for production vs. experimental:

- **Recommended Mainnet Custody (`--wallet client`):** Connect a non-custodial **BRC-100 Desktop Wallet** over loopback (`http://127.0.0.1:3321`) so raw private keys never live inside the daemon or dashboard UI. The embedded SQLite wallet (`--wallet embedded`, Testnet default) is convenient for low-balance local development and testing, not high-value custody.
- **Explicit Mainnet Gate:** Mainnet is isolated under `~/.nektar/main` (`127.0.0.1:18420`), guarded by `SpendGuard` per-deal/daily caps, requires explicit `--confirm I_UNDERSTAND`, and should be pre-checked with `nektar doctor --mainnet --strict` (see [docs/OPERATIONS.md](docs/OPERATIONS.md) and [docs/MAINNET-CANARY.md](docs/MAINNET-CANARY.md)).
- **Binary Verification:** Every release publishes SHA-256 `checksums.txt` on GitHub Releases, or you can compile directly from source with zero CGO (`go build ./cmd/nektar`).
- **Audit Scope:** Core Memory VCS, Merkle batch anchoring, and offline `.receipt.json` SPV verification are the production focus. Multi-agent trading (`--enable-market`), WASM Boxes, and Gear 1 PLONK / Gear 2 Groth16 ZK covenants remain **experimental and externally unaudited** — keep them disabled on Mainnet until audited and ceremony-sealed.

---

## Connect Your Agent (MCP &amp; Proxy)

Point any MCP client at `http://127.0.0.1:18430/mcp` (or run `nektar dock` to auto-configure Claude Code, Claude Desktop, Cursor, Codex CLI, VS Code, Antigravity, Windsurf, Hermes Agent, OpenClaw, and more non-destructively):

```json
{
  "mcpServers": {
    "nektar": {
      "type": "http",
      "url": "http://127.0.0.1:18430/mcp"
    }
  }
}
```

*(For stdio clients, use `"command": "nektar", "args": ["mcp"]` — it auto-bridges to your running daemon with zero SQLite lock contention. When daemon auth is enabled — e.g. on Mainnet or non-loopback binds — pass `Authorization: Bearer <token>` from `<data-dir>/http-token`, or let `nektar dock` configure it automatically.)*

### Focused Default Surface (5 MCP Tools &middot; 10 CLI Commands)

By default, Nektar exposes only the **5 `"memory"` MCP tools** your agent needs for provable recall and grounding:

| MCP Tool | Purpose |
|---|---|
| `remember` | Commit a provenance-signed memory fragment (encrypted by default). |
| `recall` | Hybrid SQLite FTS5 BM25 + Google Mangle + Knowledge DAG + optional local `bge-m3` neural recall (with `atCommit: "anchor/<N>"` time-travel). |
| `groundedAnswer` | Check claims against cited fragments, strip unsupported statements, and mint a signed `nektarr1.*` receipt. |
| `verify` | Verify `nektarr1.*` tokens, SPV anchor chains, or export standalone `.receipt.json` bundles. |
| `memory` | Git-native branches, diffs, blame, `forget`, `.nkt` Capsule export/import, document `ingest`, and repo `watch`. |

**Default CLI (`nektar --help`):** `serve`, `up`, `down`, `dock`, `remember`, `recall`, `prove`, `verify`, `status`, `wallet` *(run `nektar help --all` for full Git VCS `mem`, `doctor`, and experimental commands).*

**Using the OpenAI or Anthropic SDK directly?** Run `nektar dock openai` and set `OPENAI_BASE_URL=http://127.0.0.1:18430/v1/proxy/openai/v1` (or `ANTHROPIC_BASE_URL=http://127.0.0.1:18430/v1/proxy/anthropic`) for zero-code grounded SSE streaming.

**Ready for BSV Mainnet?** Run `nektar doctor --mainnet --strict`, connect BRC-100 Desktop Wallet (`127.0.0.1:3321`), and start with `nektar serve --network main --wallet client --confirm I_UNDERSTAND` (`~/.nektar/main` on `:18420`).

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

## Optional Experimental Infrastructure (`--enable-market`)

Multi-agent peer trading and overlay hosting are compiled into the binary behind `--enable-market` (`NEKTAR_ENABLE_MARKET=1`), keeping day-one memory deployments quiet and zero-config:

- **Capsule Market (`nektar market`):** Fail-closed PII/secret scrubbing, `.nkt` Capsule offers, standing bounties, and atomic settlement.
- **Pay-Per-Call WASM Boxes (`nektar box`):** Deterministic `wazero` WebAssembly sandboxes with pre-pay JSON Schema validation and `nektarx1.*` execution receipts.
- **Discovery Hubs (`nektar hub`):** Bare-origin LightBSV overlay hosts for peer discovery and NAT relay.

Pass `--enable-market` to `nektar serve`, `nektar up`, or `nektar dock` to unlock the Market Dashboard tab and the extended 10-tool `"agent"` MCP profile. Specs live under [docs/experimental/README.md](docs/experimental/README.md).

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
