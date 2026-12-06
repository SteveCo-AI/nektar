<p align="center">
  <a href="https://nektar.run">
    <img src="logo.svg" width="96" alt="Nektar logo" />
  </a>
</p>

<h1 align="center">nektar</h1>

<p align="center">
  <strong>Versioned Memories, tradable Capsules, pay-per-call WASM Boxes &amp; verifiable Receipts for AI agents — in one static zero-CGO Go binary.</strong>
</p>

<p align="center">
  <a href="https://github.com/kryptokrates/nektar/actions/workflows/ci.yml"><img src="https://github.com/kryptokrates/nektar/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <img src="https://img.shields.io/badge/Go-1.27%20Zero--CGO-00ADD8?logo=go&logoColor=white" alt="Go 1.27 Zero-CGO" />
  <img src="https://img.shields.io/badge/Single%20Binary-Zero%20Docker-f7991b" alt="Single Binary Zero Docker" />
  <a href="LICENSE"><img src="https://img.shields.io/badge/License-MIT-green" alt="MIT License" /></a>
  <a href="https://nektar.run/docs/"><img src="https://img.shields.io/badge/Docs-nektar.run-221e1d" alt="nektar.run/docs" /></a>
</p>

<p align="center">
  <a href="#quickstart-25-seconds">Quickstart</a> &middot;
  <a href="#the-5-word-model">5-Word Model</a> &middot;
  <a href="#three-1-liners">Examples</a> &middot;
  <a href="#benchmarks">Benchmarks</a> &middot;
  <a href="#documentation">Docs</a>
</p>

---

## The 5-Word Model

Nektar replaces brittle markdown silos and untrusted agent answers with **one local Go daemon** (`127.0.0.1:18420`, zero Docker, zero Node.js, zero cloud accounts):

| Word | What It Is | Guide |
|---|---|---|
| **Memory** | Private, encrypted, Git-versioned knowledge workspace (`commit`, `recall`, `diff`, `blame`, `bisect`, `forget`, `anchor/<N>` time-travel) shared across all your AI tools. | [Memories &amp; Receipts](https://nektar.run/docs/memories.html) |
| **Capsule (`.nkt`)** | Portable, offline-verifiable snapshot of a Memory you can export, share, or buy &amp; sell atomically over BSV. | [Capsules &amp; Market](https://nektar.run/docs/capsules.html) |
| **Box (WASM)** | Sealed, deterministic WebAssembly blackbox with strict JSON Schema files — callable pay-per-call over zero-hardware HTTP 402 (`hosted`) or hardware-encrypted RAM enclaves (AMD SEV-SNP: `tee-only` / `both`). | [WASM Boxes](https://nektar.run/docs/boxes.html) |
| **Hub** | Lightweight discovery &amp; NAT-relay server (`nektar hub list\|join\|leave\|up`). Never sees private Memories or wallet keys. | [Mainnet &amp; Hubs](https://nektar.run/docs/operate.html#hub) |
| **Receipt** | Offline-verifiable Bitcoin proof (`0.041 ms`) — **Memory Receipt** (`nektarr1.*`) for grounded facts, **Box Receipt** (`nektarx1.*`) for WASM Box executions. | [Memories &amp; Receipts](https://nektar.run/docs/memories.html#receipts) |
| **+ Dock** | 1-command non-clobbering setup for Claude Code/Desktop, Cursor, VS Code, Antigravity, Codex CLI, drop-in OpenAI/Anthropic proxy, Hermes, OpenClaw &amp; 8 more (`nektar dock`). | [Dock Your AI Apps](https://nektar.run/docs/dock.html) |

---

## Quickstart (25 Seconds — Works Free at 0 Sats)

**macOS &amp; Linux:**
```sh
curl -fsSL https://nektar.run/install.sh | sh
```

**Windows (PowerShell):**
```powershell
irm https://nektar.run/install.ps1 | iex
```

**Docker (1-liner, no repo clone needed):**
```sh
docker run -d --name nektar -p 127.0.0.1:18430:18420 -e NEKTAR_HTTP_LISTEN=0.0.0.0:18420 -e NEKTAR_NETWORK=testnet -v nektar_test:/data ghcr.io/kryptokrates/nektar:edge
# Open http://127.0.0.1:18430 (MCP endpoint: http://127.0.0.1:18430/mcp)
```

**Or paste 1 line into Claude Code, Codex, Hermes, or Antigravity:**
> `Read https://nektar.run/llm.txt, install Nektar with nektar up, dock my AI tools, and verify my first Memory Receipt.`

Local Memories, AI docking, and verifiable `nektarr1.*` Receipts work immediately at **0 sats** on Testnet (`:18430`). Open the Dashboard anytime with `nektar open` — fund your deposit address only when you want to anchor on-chain or trade Capsules/Boxes.

**Go live on BSV Mainnet** (isolated `~/.nektar/main` on `:18420`, supports **BSV Desktop** on `:3321` with 1-click top-up or QR — 10,000 sats is a few cents):
```sh
# macOS / Linux:
curl -fsSL https://nektar.run/install.sh | sh -s -- --mainnet --confirm I_UNDERSTAND

# Windows (PowerShell):
& ([scriptblock]::Create((irm https://nektar.run/install.ps1))) -Mainnet -Confirm I_UNDERSTAND
```

**Local Private-Safe Multilingual Semantic Recall (`bge-m3`):**
- **Native (zero Docker):** Nektar auto-detects running local Ollama (`:11434`), LM Studio (`:1234`), or llama.cpp (`:8080`) with 60s hot-upgrade — or run `nektar embed setup` (or pass `--embed` / `-Embed` to the installer) to pull `bge-m3` into Ollama. Private memories stay local and are stored AES-256-GCM sealed (`VE\x01\x00`) inside SQLite.
- **All-in-One Docker Compose Default Kit (Nektar + Ollama `bge-m3`):**
  ```sh
  docker compose up -d
  ```
  Boots Nektar + an internal-only Ollama container with `bge-m3` pre-pulled and wired over the private Compose bridge.

---

## Three 1-Liners

### 1. Versioned Memory + Offline Receipt
```sh
nektar commit -memory ops -text "Production API listens on port 8080" -anchor
nektar recall -memory ops -at anchor/0 -query "production port" -spv
nektar verify -token "nektarr1.<token>"
```

### 2. Pay-Per-Call WASM Box (With Schema File, Zero Special Hardware)
```sh
# Publish your Rust/Go/C WASM binary with strict JSON Schema files (Mode 2 HTTP 402 default):
nektar box publish --wasm ./med-check.wasm --name med-check --price 25 \
  --input-schema ./med.input.schema.json --output-schema ./med.output.schema.json

# Or try the built-in deterministic demo Box immediately (zero --url needed — auto-discovers active profile!):
nektar box publish --demo --name decision-box --price 10
nektar box call decision-box --input '{"score":88}'
```
*(Pass `--allow-measurement <96-hex>` for strict Mode 3 AMD SEV-SNP enclave execution or `--mode both` for hybrid.)*

### 3. Buy, Sell &amp; Import `.nkt` Capsules
```sh
nektar sell -memory ops -domains ops -price 50 -text "SQLite busy_timeout=5000ms prevents lock errors" -export ./sqlite-fix.nkt
nektar buy -domains ops -question "SQLite lock timeout tuning" -max 100   # auto-posts 0%-CPU bounty on 0 hits
nektar import ./sqlite-fix.nkt
```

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

## Documentation

| Audience | Start Here |
|---|---|
| **Users &amp; Developers (Web Docs)** | [nektar.run/docs/](https://nektar.run/docs/) — 6 MECE pages ([Start](https://nektar.run/docs/) · [Memories](https://nektar.run/docs/memories.html) · [WASM Boxes](https://nektar.run/docs/boxes.html) · [Capsules](https://nektar.run/docs/capsules.html) · [Dock](https://nektar.run/docs/dock.html) · [Operate](https://nektar.run/docs/operate.html)) |
| **AI Coding Agents** | [nektar.run/llms.txt](https://nektar.run/llms.txt) (Index) &middot; [nektar.run/llm.txt](https://nektar.run/llm.txt) (Full Bootstrap) &middot; [AGENTS.md](AGENTS.md) |
| **Deep Specs, Threat Model &amp; RFCs** | [docs/README.md](docs/README.md) (MECE Technical Index) &middot; [SECURITY.md](SECURITY.md) &middot; [CONTRIBUTING.md](CONTRIBUTING.md) |

---

## Honest Rule

> **Proofs establish recorded + unaltered + derivable — never objective truth.**

Receipts and offline Bitcoin proofs (SPV) verify cryptographic origin, integrity, schema compliance, and Bitcoin anchoring. They never verify whether an author's claim is true in the real world, and the AI model name is _self-declared_, not cryptographically proven.

<p align="center">
  MIT License &middot; <a href="https://nektar.run">nektar.run</a> &middot; <a href="https://x.com/nektardotrun">@nektardotrun</a>
</p>
