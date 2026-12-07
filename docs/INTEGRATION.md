# Integrating Agents with Nektar — MCP, Proxy & Receipt Verification

Connect any MCP-capable AI agent or custom LLM service to **Provable Agent Memory** (`remember → anchor → prove → verify`) using a single zero-CGO Go binary (`nektar`).

> **Honesty Rule:** A verified receipt (`nektarr1.*` or `.receipt.json`) proves a claim was **recorded, unaltered, and derivable** from anchored memory by block time — never that the underlying statement is objectively true.

---

## 1. Start the Memory Daemon

```sh
# Foreground daemon (Testnet default on http://127.0.0.1:18430, ~/.nektar/test)
nektar serve

# Or detached background daemon + automatic IDE/agent docking
nektar up
```

In default **Memory mode**, `nektar serve`:
- Auto-fetches SPV-verified Testnet starter fuel on cold start (degrading gracefully to signed local memories if offline).
- Flushes dirty memories into on-chain BSV Merkle batch anchors every **20 seconds** (`NEKTAR_ANCHOR_CADENCE_SEC=20`).
- Exposes the focused **5-tool `"memory"` MCP profile** at `http://127.0.0.1:18430/mcp` (and stdio via `nektar mcp`).

---

## 2. Standard MCP Client Configuration

### One-Command Auto-Docking (Recommended)

`nektar dock` non-destructively merges Nektar into your installed client configs (always previewable with `--dry` and reversible with `--uninstall`):

```sh
nektar dock --client auto --dry     # Preview config diffs across installed apps
nektar dock --client auto           # Wire detected clients (Claude, Cursor, Codex, VS Code, Hermes, ...)
nektar dock claude --uninstall      # Revert cleanly
```

Supported `--client` targets: `auto`, `claude`, `claude-desktop`, `cursor`, `vscode`, `codex`, `antigravity`, `windsurf`, `zed`, `cline`, `roo-code`, `continue`, `opencode`, `gemini`, `open-webui`, `postman`, `hermes`, `openclaw`, `goose`, `openai`.

### Manual MCP JSON (Streamable HTTP or Stdio)

**Streamable HTTP** (recommended when `nektar serve` or `nektar up` is running):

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

**Stdio** (auto-bridges to a running daemon so multiple agent windows share one SQLite WAL without lock contention):

```json
{
  "mcpServers": {
    "nektar": {
      "command": "nektar",
      "args": ["mcp"]
    }
  }
}
```

### Runtime-Specific Integration Notes

- **Claude Code (`nektar dock claude`):** Wires `~/.claude.json` (`mcpServers.nektar`), native Go lifecycle hooks in `~/.claude/settings.json` (`SessionStart`, `UserPromptSubmit` prefetch, and `Stop` receipt verification via `nektar dock hook verify-receipt`), and `~/.claude/skills/nektar-memory/SKILL.md`.
- **OpenAI Codex CLI (`nektar dock codex`):** Non-destructively merges `[mcp_servers.nektar]`, top-level `notify = ["nektar", "dock", "hook", "verify-receipt", "--codex"]` in `~/.codex/config.toml`, and `~/.codex/skills/nektar-memory/SKILL.md`.
- **Hermes Agent & OpenClaw (`nektar dock hermes` / `nektar dock openclaw`):** Extracts the `//go:embed`'d zero-dependency memory-slot plugins into `~/.hermes/plugins/hermes-memory-nektar/` (`memory.provider: nektar`) or `~/.openclaw/plugins/nektar/` (`plugins.slots.memory: "nektar-memory"`).

---

## 3. Default 5-Tool `"memory"` MCP Surface

| Tool | Purpose |
|---|---|
| `remember` | Record a provenance-signed memory fragment (`text`, optional `memory`, `path`, `branch`, `public`, `autoAnchor`). |
| `recall` | Hybrid SQLite FTS5 BM25 + Google Mangle + Knowledge DAG + optional local HNSW recall (`query`, optional `memory`, `atCommit`). |
| `groundedAnswer` | Verify structured claims (`[{text, cites, quotes}]`) against cited fragments, strip unsupported claims, and mint a signed `nektarr1.*` receipt + `verifyUrl` + `footer`. |
| `verify` | Verify `nektarr1.*` receipts, SPV anchor chains, or export a standalone `.receipt.json` `AuditBundle` (`action: "prove"`). |
| `memory` | Git-native Memory & `.nkt` Capsule management (`list`, `read`, `tree`, `log`, `diff`, `branch`, `merge`, `forget`, `anchor`, `export`, `import`, `ingest`, `watch`). |

> **Need Capsule Market, WASM Boxes & Hubs?** Start the daemon with `nektar serve --enable-market` (or `NEKTAR_ENABLE_MARKET=1` / `nektar dock --enable-market`) to switch the default MCP profile from `"memory"` (5 tools) to `"agent"` (10 tools: adds `ontology`, `market`, `box`, `network`, `node`; `NEKTAR_TOOL_PROFILE=operator` adds `security`).

---

## 4. Zero-Code OpenAI & Anthropic Memory Proxy

If your service uses the OpenAI or Anthropic SDK directly instead of MCP, run `nektar dock openai` (writes `~/.nektar/openai.env`):

```sh
export OPENAI_BASE_URL="http://127.0.0.1:18430/v1/proxy/openai/v1"
export ANTHROPIC_BASE_URL="http://127.0.0.1:18430/v1/proxy/anthropic"
```

- Automatically recalls relevant local memories and streams grounded SSE responses.
- Raw conversation capture is **off by default** (opt in per request with `X-Nektar-Capture: 1`).
- Scope a request to a single Memory with `X-Nektar-Shard: <memory-name>`.
- When `NEKTAR_HTTP_TOKEN` is set, authenticate with `Authorization: Bearer <token>` or `X-Nektar-Token: <token>`.

---

## 5. Producing & Verifying Standalone `.receipt.json` Proofs

Third parties (customers, compliance auditors, CI pipelines) can verify an exported `.receipt.json` `AuditBundle` with **zero SQLite database, zero running daemon, and zero trust in the operator**:

```sh
# 1. Record a fact (single quotes avoid shell $500 expansion)
nektar remember 'Customer #4821 approved for $500 refund under policy v2.3'

# 2. Anchor (if not yet batch-anchored) & export a self-contained proof bundle
#    Fails closed if 0 or >1 fragments match (disambiguate with -memory <name> -seq <n>)
nektar prove "Customer #4821" -o receipt.json

# 3. Verify anywhere with the single nektar binary (zero daemon / zero SQLite)
nektar verify receipt.json
```

### HTTP Verification Endpoints

- `POST /v1/verify/bundle` — Accepts raw `.receipt.json` (`AuditBundle`) or `{"bundle": {...}}` (up to 8 MiB) and returns SPV + grounding verdict JSON (`ok`, `verdict`, `anchorTxId`, `blockHeight`, `merkleRoot`, `claims`, `truthNote`).
- `GET /verify` — Browser drag-and-drop / file-picker `.receipt.json` verifier and `#nektarr1.*` zero-Referer-leakage fragment portal.
- `GET /v1/verify/{token}` & `POST /v1/verify` — Inspect a `nektarr1.*` receipt token on the issuing node.
- `POST /v1/remember`, `POST /v1/recall`, `POST /v1/answer` — Direct JSON REST equivalents of the core memory loop (schema at `GET /v1/openapi.json`).
