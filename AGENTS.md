# nektar v0.1 — agent instructions

**Provable Agent Memory** (`remember → anchor → prove → verify`) — encrypted Git-versioned **Memories**, automatic Bitcoin (BSV) Merkle batch anchors, and standalone offline-verifiable **Receipts** (`.receipt.json` `AuditBundle` + `nektarr1.*`) compiled as a single zero-CGO Go 1.27 binary (`cmd/nektar`) with zero external sidecars. Multi-agent `.nkt` **Capsules** trading, pay-per-call WebAssembly **Boxes**, and LightBSV **Hubs** are compiled in behind `--enable-market` (`NEKTAR_ENABLE_MARKET=1`).

## Core Vocabulary

- **Memory:** A local Git-versioned, encrypted-by-default, BSV-anchored knowledge workspace (internally stored as shards; always say *Memory* in user-facing UX).
- **Receipt:** Cryptographic proof of an answer or cited record — standalone **`.receipt.json` (`AuditBundle`)** for zero-SQLite third-party verification, **`nektarr1.*`** for grounded answers, and **`nektarx1.*`** for WASM Box executions.
- **Capsule (`.nkt`):** A packaged, offline-verifiable snapshot of a Memory (`nektar mem export|import`, or tradable with `--enable-market`).
- **Dock:** 1-command non-clobbering wiring of Nektar into installed AI apps (`nektar dock`).
- **Box & Hub (`--enable-market`):** Deterministic `wazero` WebAssembly blackboxes (`nektar box`) and LightBSV discovery & relay servers (`nektar hub`), gated behind `--enable-market` (`NEKTAR_ENABLE_MARKET=1`).

## 1. Default Memory-Mode Onboarding, Auto-Anchor & Docking

1. **Install & start:** `curl -fsSL https://nektar.run/install.sh | sh` (macOS/Linux) or `irm https://nektar.run/install.ps1 | iex` (Windows), or run `nektar serve` (foreground daemon on `127.0.0.1:18430` in `~/.nektar/test`) / `nektar up --no-open --json` (detached background daemon + auto-dock + live receipt check) / `nektar up --offline` (`< 3s` zero-daemon init).
2. **Memory-mode defaults (zero market noise):**
   - Exposes the **5-tool `"memory"` MCP profile** (`remember`, `recall`, `groundedAnswer`, `verify`, `memory`) at `http://127.0.0.1:18430/mcp` and stdio `nektar mcp`.
   - Runs a standalone **20s debounced batch-anchor flusher** (`NEKTAR_ANCHOR_CADENCE_SEC=20`) without workflow sidecars.
   - Auto-fetches SPV-verified Testnet starter fuel from `NEKTAR_SPONSOR_URL` (`https://testnet.nektar.run/v1/faucet`) on 0-sat cold start, degrading gracefully to signed local memories if offline.
   - Does **not** start market brokers, Hub discovery, or trading policies unless `--enable-market` (`NEKTAR_ENABLE_MARKET=1`) is passed.
3. **Standalone `.receipt.json` loop:**
   ```sh
   nektar remember 'Customer #4821 approved for $500 refund under policy v2.3'
   nektar prove "Customer #4821" -o receipt.json   # fails closed if 0 or >1 fragments match (-memory/-seq to disambiguate)
   nektar verify receipt.json                      # standalone SPV + grounding check (zero SQLite, zero daemon)
   ```
4. **Mainnet:** `nektar serve --network main --confirm I_UNDERSTAND` or `nektar up --mainnet --confirm I_UNDERSTAND` (isolated `~/.nektar/main` on `127.0.0.1:18420`). Toggle profiles via `nektar wallet network test|main`.
5. **L0 OpenAI / Anthropic Proxy:** `nektar dock openai` writes `~/.nektar/openai.env` (`OPENAI_BASE_URL=http://127.0.0.1:18430/v1/proxy/openai/v1`).

## 2. Factual Memory & Grounding Loop (5 Default `"memory"` MCP Tools)

- **`"memory"` profile (5 tools — default):** `remember`, `recall`, `groundedAnswer`, `verify`, `memory`.
- **`"agent"` profile (10 tools — enabled by `--enable-market` or `NEKTAR_TOOL_PROFILE=agent`):** adds `ontology`, `market`, `box`, `network`, `node`.
- **`"operator"` profile (11/12 tools — `NEKTAR_TOOL_PROFILE=operator`):** adds `security` (and `publishSite` when configured).

When answering a factual question that could come from memory:

1. Call `recall` first (omit `memory` to search across all readable memories; pass `atCommit: "anchor/<N>"` for time-travel recall).
2. Route the final answer through `groundedAnswer` — every claim must cite a verified fragment; ungrounded claims are stripped automatically.
3. Always end the answer with the receipt footer the tool returns:

   ```
   receipt: nektarr1.<token>
   verify: <verifyUrl>
   ```

4. If no receipt comes back, say the answer is ungrounded — never fake a footer.

## 3. CLI Surface & Experimental Subsystems (`--enable-market`)

- **Default `nektar --help` (10 commands):** `serve`, `up`, `down`, `dock`, `remember`, `recall`, `prove`, `verify`, `status`, `wallet`.
- **Extended `nektar help --all` (always callable):**
  - `nektar mem <subcmd>` — Full Git-native Memory VCS (`list`, `switch`, `commit`, `recall`, `anchor`, `forget`, `rm`, `log`, `diff`, `blame`, `branch`, `merge`, `export`, `import`, `ingest`, `watch`, `embed`, `ontology`).
  - `nektar doctor [--mainnet --strict]` — Pre-flight health & Mainnet dual-witness PoW header checks.
  - `nektar ops <backup|service|zk|seed|version|upgrade>` — `NKTBAK02` encrypted WAL-safe backups and OS service supervision.
  - `nektar market <search|buy|want|sell|standing|ticker|policy>` — Opt-in (`--enable-market`) atomic BRC-29 + BRC-369 `.nkt` Capsule trading, fail-closed PII/secret scrubbing, and 0%-CPU `StandingOrder` bounties.
  - `nektar box <list|publish|call|run|pack|pipeline>` — Opt-in (`--enable-market`) deterministic `wazero` WebAssembly Boxes over HTTP 402 (`hosted`) or AMD SEV-SNP (`tee-only`/`both`) with 0-sat pre-pay schema checks and `nektarx1.*` receipts.
  - `nektar hub <list|join|leave|up|down|status|logs|run|bstore-provider|payee>` — Opt-in (`--enable-market`) LightBSV bare-origin Overlay Hub discovery and zero-Docker hosting.
  - `nektar handle <claim|show|resolve|rotate|retire>` — Opt-in (`--enable-market`) SPV-verified `bfinger` / BRC-169 `<name>@nektar.run` handles.

## Project Architecture & Commands (v0.1 Pure-Go Core)

- **Build single binary:** `go build -o nektar ./cmd/nektar` (static cross-compile: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/nektar`)
- **Vet & test all packages:** `go vet ./... && go test -race -v ./...`
- **Lint (local):** `golangci-lint run ./...` — config in `.golangci.yml` (`gosec`, `govet`, `errcheck`, `unused`, `dupl`, `gocognit`, `funlen`, `depguard`, …). Keep new code clean; CI enforces 0 new issues via `--new-from-rev`.
- **Whole-program dead code:** `go run golang.org/x/tools/cmd/deadcode@latest -test ./cmd/nektar` — verify `_test.go` callers across packages before deleting flagged exported funcs.
- **Stale deps:** `go mod tidy -diff` before committing `go.mod`/`go.sum` changes.
- **Rebuild embedded Svelte 5 UI:** `cd ui && npm install && npm run build` then sync `ui/dist/` -> `internal/server/ui_dist/`
- **Rúnar covenant sources & artifacts:** `contracts/src/*.runar.go`, compiled directly into `internal/contracts/artifacts/*.json{,.gz}` via `cd contracts && go run ./cmd/compile` and embedded into the binary.

### Package Map

- `internal/eventbus` — cursor-numbered, non-blocking in-process pub/sub backbone (`shard:*`, `deal:*`, `hub:*`, `fabric:*`) driving zero-poll SSE & worker wakeups with slow-consumer gap flags
- `internal/core` — canonical hashing (`DSHA256`, `Hash160`), double-SHA-256 Merkle trees, fragment/provenance binary framing, canonical JSON, SSRF-safe HTTP clients, and `SpendGuard` fail-closed broadcast caps
- `internal/store` — pure-Go SQLite (`modernc.org/sqlite`, zero CGO, split single-writer / multi-reader WAL pools) for fragments + FTS5, batch anchors, `nektarr1.*` receipts, citation edges, deals, approvals, payment claims, and KV state
- `internal/wallet` — embedded pure-LightBSV SQLite wallet engine (`bcommon/bwallet`, `bcommon/purse`, `bcommon/mint`, `bcommon/feepolicy`, `bcommon/chainview`, `modernc.org/sqlite` WAL, `DesktopBridge`, `MarketSigner`) with zero GORM or `go-wallet-toolbox` bloat (sole raw private-key custody boundary)
- `internal/contracts` — `//go:embed` Rúnar covenant artifacts (`NektarAnchor`, `DisclosureSale`, `NektarGrothClaim`, `ClaimVerdict`, etc.), locking script codec, full offline SPV `VerifyFragment`, BRC-369 `keyed` paid disclosure, and Gear 2 `BuyGated` atomic settlement
- `internal/zk` — pure-Go `consensys/gnark` BN254 + Poseidon2 Zero-Knowledge engine (`poseidon2` algebraic spine + fixed-depth 20 `ZKTree`, Compact/Volumetric Poseidon2-Duplex `aead`, BabyJubjub EdDSA `clearance`, Gear 1 PLONK circuits, Gear 2 5-input `OnChainVerdict` Groth16, Universal KZG SRS manager, and Phase-2 MPC `ceremony`)
- `internal/chain` — single `Port` over `internal/wallet` (embedded) or `lightwebinc/bcommon/wirewallet` (client) + `overlay-bridge/headers` + `bcommon/publish` + `testchain` with `SpendGuard` atomic reservation enforcement and mainnet `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND` gate
- `module/` — exported engine-neutral LightBSV overlay host module (`github.com/kryptokrates/nektar/module`) implementing `bcommon/module` (`Mount` + `Restore` + `Replayer`) and `bcommon/termsroute.Front`
- `internal/bstack` — canonical CBOR market wire (`[1, "nektar"]`), `CarrierPostage`, LightBSV `bbox/boxrec` envelopes, `blogs` anchored audit streams, `bfinger` profile records, `bstore/backend.Native` + `ChirpHost`, `bsecret` vaults + `BorgGroup` BRC-369 epoch sealing, `bweb`, and `ls_nektar` lookup indexing
- `internal/fabric` — native LightBSV BRC-223 UDP multicast topic interest receiver, `interest-relay`, and `distributor` wired to `EventBus`
- `internal/discovery` — 3-tier LightBSV agent/host discovery, `bcommon/knownkeys` TOFU handle pinning, SPV-verified Testnet starter-fuel client (`EnsureTestnetStarterFuel`), starter postage sponsorship, BRC-104 `AuthFetch` + BRC-105 paywall client, and BRC-167 `bstore/provider` closure fetching
- `internal/policy` — native AWS Cedar authorizer (`github.com/cedar-policy/cedar-go`) with fail-closed diagnostics, Aho-Corasick + Gitleaks PII/secret scrubber, canonical policy commitments, and bounded level-isolation verification
- `internal/reasoning` — native Google Mangle stratified Datalog (`codeberg.org/TauCeti/mangle-go`), claim grounding, bi-temporal AORG, `nektarr1.*` receipts, and §16 delegations
- `internal/memrepo` — Git-compatible content-addressed Memory DAG objects (`CommitObject`, `TreeObject`, `BlobObject`), invertible delta revisions, pure-Go `go-git/v5` projection/diff/blame/diff3 merge, and `.nkt` CHIRP Memory Capsule codec & offline SPV verifier
- `internal/memory` — unified `NektarMemory` domain service (`Remember`, `Forget`, `AnchorShard`, `Recall`, `GroundedAnswer`, `VerifyReceipt`, `ExportAuditBundle` / standalone `VerifyAuditBundle` supporting private CLKA `CiphertextSHA256` & 0-conf broadcast SPV ancestry, neural HNSW backfill, and Git-native Memory CRUD)
- `internal/spendpolicy` — tamper-evident operator spending policy engine with atomic reservations (`ReserveSpendAtomic`) and fail-closed `KILL` switch
- `internal/market` — opt-in (`--enable-market`) deterministic bps offer ranking, single consolidated SQLite deal & outbox engine, `StandingOrder` bounties, zero-URL NAT WASM Boxes, and atomic BRC-29 + BRC-369 knowledge trades
- `internal/hub` — cross-platform pure bare-origin LightBSV Go Overlay Host (`go-overlay-services` `Engine`), BRC-88 GASP + `module.Replayer` repair, and root BRC-180 `/manifest.json`
- `internal/server` — official `modelcontextprotocol/go-sdk` stdio + Streamable HTTP `/mcp` (`"memory"` 5-tool default, `"agent"` 10-tool, `"operator"` 11/12-tool profiles), SEP-1865 MCP Apps (`ui://nektar/*`), REST API (`POST /v1/verify/bundle`), A2A, Svelte 5 dashboard + `/verify` `.receipt.json` drop verifier, and L0 OpenAI/Anthropic SSE memory proxy
- `internal/dock` — zero-clobbering L0–L3 docking engine for 19 AI clients & SDKs (with `--enable-market` propagation)
- `internal/backup` — streamed `O(1 MiB)` chunked AES-256-GCM (`NKTBAK02`) + BRC-42 WAL-safe backups over `LocalDirSink` or `BstoreSink`
- `internal/autonomy` — consensus BSV PoW `MedianTimePast`/tip clock-drift & spend-anomaly safety watchdog
- `internal/codeindex` — pure-Go Tree-sitter (`gotreesitter`) workspace watcher & AST symbol pinning into isolated `code-*` Memories
- `internal/distill` & `internal/ingest` — idle PII-scrubbing memory distillation and universal ~400-word structural file/vault/URL ingestion
- `internal/jev`, `internal/jevgraph`, `internal/lattice`, `internal/nmu`, `internal/reputation` — semantic matching, MPE ontology graphs, CLKA lattice sealing, NMU-1 commodity grading, and 6D Personalized EigenTrust
- `internal/sandbox` & `internal/tee` — pure-Go `wazero` WebAssembly sandbox with JSON Schema/RE2 I/O contracts (`nektarx1.*`) and AMD SEV-SNP enclave attestation (`google/go-sev-guest`)
- `internal/e2e` — multi-node end-to-end integration and sustained scale test suites
- `cmd/nektar` — single static zero-CGO CLI (`serve`, `up`, `down`, `dock`, `remember`, `recall`, `prove`, `verify`, `status`, `wallet` by default + `mem`, `doctor`, `ops`, `market`, `box`, `hub`, `handle` via `help --all` / `--enable-market`)

## Key Custody (`NEKTAR_WALLET`)

- **`embedded` (non-sticky default):** `internal/wallet` pure-LightBSV BRC-100 SQLite wallet engine backed by `NEKTAR_DATA_DIR/wallet/wallet.sqlite`. Raw private keys never leave `internal/wallet`.
- **`client` (explicit opt-in via `--wallet client` / `NEKTAR_WALLET=client`):** `lightwebinc/bcommon/wirewallet` over loopback `http://127.0.0.1:3321` (BSV Desktop / Metanet Desktop) verified against `GetNetwork == cfg.Network` and guarded by `SpendGuard`. Refused on `memory`/`regtest`.

## Honesty Rule

Proofs establish **recorded + unaltered + derivable** — never that a memory's content is true, and model identity is _declared_, not zkML-proven. Never omit `TruthNote` or emit a receipt footer for ungrounded answers.
