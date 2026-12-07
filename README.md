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
  <a href="#connect-your-agent-mcp--proxy">MCP Config</a> &middot;
  <a href="#benchmarks">Benchmarks</a> &middot;
  <a href="#documentation">Docs</a>
</p>

---

## Why Nektar

If you build or operate support, ops, finance, or compliance-adjacent AI agents, markdown files and vector databases cannot answer a simple audit question when a decision is disputed: **"What exact record did your agent rely on at that moment, and has anyone edited it since?"**

Nektar is a single local Go daemon (`127.0.0.1:18430`, zero Docker, zero Node.js, zero cloud account) built around one verifiable loop:

```
remember  →  anchor  →  prove  →  verify
```

1. **Remember:** Your agent commits signed, encrypted-by-default facts into a Git-versioned local SQLite workspace (`0.47 ms`).
2. **Anchor:** Nektar automatically batches dirty memories every 20 seconds into a tamper-evident Merkle root anchored on Bitcoin (BSV).
3. **Prove:** `nektar prove` produces a self-contained `.receipt.json` bundle binding the cited claim, author signature, Merkle inclusion path, and block header proof (failing closed if a query is ambiguous).
4. **Verify:** Hand `receipt.json` to any customer, counterparty, or auditor — they verify it offline in `0.041 ms` (`nektar verify receipt.json` or drag-and-drop at `/verify`) with **zero SQLite database, zero running server, and zero trust in you**.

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

**From Go 1.27+ source:**
```sh
go install github.com/kryptokrates/nektar/cmd/nektar@latest
```

### 2. Start the Memory Daemon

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

**Ready for BSV Mainnet?** Run `nektar serve --network main --confirm I_UNDERSTAND` (isolated `~/.nektar/main` on `:18420`; 10,000 sats is fractions of a cent — see [docs/OPERATIONS.md](docs/OPERATIONS.md) and [docs/MAINNET-CANARY.md](docs/MAINNET-CANARY.md)).

---

## Benchmarks

Measured on identical hardware (`Intel Core i7-9750H`, Windows amd64, Go 1.27 zero-CGO — full methodology in [BENCHMARKS.md](BENCHMARKS.md)):

| Operation | Legacy TypeScript | **Nektar v0.1 (Pure-Go)** | Speedup |
|---|---:|---:|---:|
| **Remember** (signed + SQLite search index) | `3.470 ms/op` | **`0.469 ms/op`** | **7.4×** |
| **Anchor append** (on-chain commitment + verify) | `55.622 ms/op` | **`10.188 ms/op`** | **5.5×** |
| **Offline Bitcoin proof check (SPV)** | `0.194 ms/op` | **`0.041 ms/op`** | **4.7×** |
| **Access-control check (AWS Cedar)** | `0.621 ms/op` | **`0.00175 ms/op`** | **355×** |
| **Single binary &amp; cold boot** | Node 24 + 500 MB+ RAM | **`27.4 MB` binary · `22.3 MB` RAM** | **`1.07s` boot** |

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
| [nektar.run/docs/](https://nektar.run/docs/) &middot; [nektar.run/llm.txt](https://nektar.run/llm.txt) | Interactive CLI/MCP handbook and single-file LLM bootstrap manual ([AGENTS.md](AGENTS.md)). |

---

## Honest Rule

> **Proofs establish recorded + unaltered + derivable — never objective truth.**

Receipts and offline Bitcoin SPV proofs verify cryptographic origin, integrity, grounding against cited records, and consensus block-time anchoring. They never prove that an author's statement is true in the real world, and the AI model identifier is _declared_, not zkML-proven.

<p align="center">
  MIT License &middot; <a href="https://nektar.run">nektar.run</a> &middot; <a href="https://x.com/nektardotrun">@nektardotrun</a>
</p>
