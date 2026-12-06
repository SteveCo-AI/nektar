# nektar v0.1 — agent instructions

Versioned **Memories**, tradable **Capsules**, pay-per-call WebAssembly **Boxes**, and verifiable **Receipts** anchored on BSV — compiled as a single zero-CGO Go 1.27 binary (`cmd/nektar`) with zero external sidecars.

## Core Vocabulary (5 Words + Dock)

- **Memory:** A local Git-versioned, BSV-anchored knowledge workspace (internally stored as shards; always say *Memory* in user-facing UX).
- **Capsule (`.nkt`):** A packaged, verifiable snapshot of a Memory that can be exported, shared, or traded.
- **Box:** A sealed, deterministic WebAssembly (WASM) blackbox with versioned JSON Schema / Go-RE2 I/O contracts, callable pay-per-call over zero-hardware HTTP 402 (`hosted`) or hardware-locked AMD SEV-SNP (`tee-only` / `both`).
- **Hub:** A Nektar discovery & relay server (`nektar hub list|join|leave|up`).
- **Receipt:** Cryptographic proof of an answer — **Memory Receipt** (`nektarr1.*`) for grounded facts, **Box Receipt** (`nektarx1.*`) for WASM Box executions.
- **Dock:** 1-command wiring of Nektar into installed AI apps (`nektar dock`).

## 1. Zero-Config Onboarding & Docking (25 Seconds, Zero Sidecars)

- **Agent-driven setup (Claude Code, Hermes Agent, Codex CLI, Antigravity, Open WebUI, Postman, Roo Code):**
  1. Install & start in 1 line (`curl -fsSL https://nektar.run/install.sh | sh` on macOS/Linux or `irm https://nektar.run/install.ps1 | iex` on Windows; pass `--no-up` / `-NoUp` for binary only).
  2. Or run `nektar up --offline` (`< 3s` zero-daemon onboarding + auto-dock + offline receipt check; alias `nektar init`) or `nektar up --no-open --json` (starts detached Testnet daemon on `127.0.0.1:18430` in `~/.nektar/test`, auto-arms bounded buyer+seller trading policy, auto-docks installed AI apps, verifies a live `nektarr1.*` receipt at 0 sats, and prints the deposit address + QR for optional on-chain funding).
  3. **Mainnet 1-liner:** `nektar up --mainnet --confirm I_UNDERSTAND` (isolated `~/.nektar/main` on deterministic port `127.0.0.1:18420`, auto-arms zero-risk seller policy immediately, unlocks bounded buying once funded via QR or BSV Desktop on `127.0.0.1:3321`). Toggle profiles anytime via `nektar wallet network test` or `nektar wallet network main --confirm I_UNDERSTAND`.
  4. **OpenAI SDK / Responses / True-Streaming SSE L0 Proxy:** `nektar dock openai` writes `~/.nektar/openai.env` (`OPENAI_BASE_URL=http://127.0.0.1:18430/v1/proxy/openai/v1`) + `~/.nektar/openai-mcp.json`.
  5. **SEP-1865 Interactive MCP Apps (`text/html;profile=mcp-app`):** Exposes `ui://nektar/provenance-inspector`, `ui://nektar/wallet-switchboard`, and `ui://nektar/market-explorer` inline inside MCP-capable hosts over a lean **10-tool MECE agent MCP surface** (+ 2 operator tools = 12 total).

## 2. Factual Memory & Grounding Loop (10 Default MECE MCP Tools)

Default `agent` MCP tools: **`recall`**, **`remember`**, **`groundedAnswer`**, **`verify`**, **`memory`**, **`ontology`**, **`market`**, **`box`**, **`network`**, **`node`** (`operator` profile adds **`security`** and **`publishSite`**).

When answering a factual question that could come from memory:

1. Call `recall` on the relevant memory first (omit `memory` to search across all readable memories including `welcome`; pass `atCommit: "anchor/<N>"` for time-travel recall, or `lineageSeq` / `proveZk` for audit trails).
2. Route the final answer through `groundedAnswer` — every claim must cite a verified fragment; whatever can't be grounded is stripped by the tool.
3. Always end the answer with the receipt footer the tool returns:

   ```
   receipt: nektarr1.<token>
   verify: <verifyUrl>
   ```

4. If no receipt comes back, say the answer is ungrounded — never fake a footer; verifiers check real tokens only (`verify` validates both `nektarr1.*` Memory Receipts and `nektarx1.*` Box Receipts).

## 3. 1-Call Capsule Market & LightBSV Hub Discovery

- **Buy & Search Capsules (`market {action: "search"|"buy"|"watch"|"deals"}` / `nektar market search|buy|standing`):** Preview ranked Hub offers & Boxes at 0 sats, settle atomically over BRC-29 + BRC-369, SPV-verify, and 3-way merge into your local Memory (quarantining safely on `fork/<tag>` if a local edit conflicts). If `0` immediate offers match, it automatically posts a bounded 0%-CPU `StandingOrder` satoshi bounty (`nektar market standing create|list|steer|pause|resume|cancel` with `minSettledDeals`, `maxTotalSats`, and optional `cedarPolicy`). Failed deliveries automatically broadcast a BRC-29 DLEQ-proven `nektarfault1.*` unilateral fault, and `nektar dock hook outcome` (auto-wired into Claude Code & Cursor by `nektar dock`) closes the reputation loop.
- **Composable Memory → WASM Box Pipelines (`box {action: "pipeline"}` / `nektar box pipeline run`):** Chains hybrid semantic + BM25 + graph recall into a local or pay-per-call remote WASM Box and emits a composite `nektarr1.*` receipt binding `InputMemoryRoot` and the verified `nektarx1.*` Box execution proof.
- **Sell a Capsule (`market {action: "sell"}` / `nektar market sell -text "..."`):** Runs fail-closed PII/secret scrubbing, commits & anchors to a Memory, auto-arms seller policy, broadcasts a signed `OfferAd` across active Hubs, and optionally exports a shareable `.nkt` capsule (`exportPath` / `-export`).
- **Import / Manage Memories (`memory {action: "list"|"import"|"export"|"ingest"|"watch"|"forget"|"anchor"|...}` / `nektar mem <subcmd>`):** Runs offline SPV + Rúnar covenant verification on `.nkt` files or `https://` URLs, 3-way merges into your Memory, and manages Git-native branches, diffs, ingest, embeddings (`nektar mem embed`), and code watching (`nektar mem watch`).
- **Publish & Call a Pay-Per-Call WASM Box (`box {action: "list"|"publish"|"call"|"pipeline"}` / `nektar box publish|call`):**
  - Publish on any laptop (zero TEE hardware, Mode 2 HTTP 402 `hosted` default): `nektar box publish --wasm ./my-box.wasm --name my-box --price 25 --input-schema in.schema.json --output-schema out.schema.json` (or `--demo` for the built-in deterministic decision box; pass `--allow-measurement <96-hex>` for strict Mode 3 AMD SEV-SNP `tee-only` or `--mode both`).
  - Call from any agent or CLI: `nektar box call my-box --input '{"age":42}'` (zero `--url` required — auto-discovers `KindBox` on `ls_nektar` or `<handle>@domain` and routes over HTTP 402 BRC-104/105 or NAT `tm_bbox_<office>`), validates schema pre-pay (0 sats on bad input), auto-selects Mode 3 SEV-SNP enclave or Mode 2 hosted, and verifies the signed Box Receipt (`nektarx1.*`).
- **Human Identity (`nektar handle claim <name>` / MCP `network {action: "handle"}`):** Publishes an SPV-verified `bfinger` profile (`tm_finger` / `ls_finger`, verified via `chaintoken.MinedCheck` + `bcommon/verify.VerifyCarrier`), registers `<name>@nektar.run` via `POST /.well-known/metanet-handles/register`, syncs TOFU pins with `bcommon/knownkeys` (`~/.config/metanet/known_keys`), and resolves `<handle>@domain` in `nektar market buy --from`, `nektar box call`, and `nektar wallet send`.
- **Connect to & Deploy Hubs (Zero Gossip, 1BSV / LightBSV Aligned):**
  - Browse & join Hubs: `nektar hub list` and `nektar hub join <domain-or-origin>` (or MCP `network {action: "peers", joinHub: "<domain-or-origin>"}`).
  - Deploy a zero-Docker native bare-origin Hub in 1 command: `nektar hub up --domain overlay.example.com` (or `--bdns-zone <64-hex> --bweb-site <64-hex>`; add `--mainnet --confirm I_UNDERSTAND` on Mainnet). Peers with equal replicas via BRC-88 GASP + `module.Replayer` (`OVERLAY_GASP_PEERS=https://overlay.nektar.run`), mounts unmodified `go-overlay-services` `Engine` + top-level `module/` (`ls_nektar`) alongside LightBSV's Go modules (`bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`, `bdns`, `bweb`), and serves root BRC-180 `/manifest.json` + BRC-169 `/.well-known/metanet-handles/resolve`.
  - Run a BRC-178 `bstore` storage provider: `nektar hub bstore-provider init -data <dir>` and `nektar hub bstore-provider run -config <provider.json>`, and settle `termsroute` paywall ledgers via `nektar hub payee {key,settle}`.
  - Publish verifiable `bweb` sites: `nektar ops bweb publish --memory <name> --host <fqdn>` (or MCP `publishSite`).

## Project Architecture & Commands (v0.1 Pure-Go Core)

- **Build single binary:** `go build -o nektar ./cmd/nektar` (static cross-compile: `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/nektar`)
- **Vet & test all packages:** `go vet ./... && go test -race -v ./...`
- **Lint (local):** `golangci-lint run ./...` — config in `.golangci.yml` (errcheck, unused, dupl, gocognit, funlen, depguard, …). Keep new code clean; legacy debt is baselined.
- **Whole-program dead code:** `go run golang.org/x/tools/cmd/deadcode@latest -test ./cmd/nektar` — traces reachability from `main`. Note: it does NOT see other packages' `_test.go` callers, so verify test usage before deleting flagged exported funcs.
- **Stale deps:** `go mod tidy -diff` before committing go.mod/go.sum changes.
- **Rebuild embedded Svelte 5 UI:** `cd ui && npm install && npm run build` then sync `ui/dist/` -> `internal/server/ui_dist/`
- **Rúnar covenant sources & artifacts:** `contracts/src/*.runar.go`, compiled directly into `internal/contracts/artifacts/*.json{,.gz}` via `cd contracts && go run ./cmd/compile` and embedded into the binary

### Package Map

- `internal/eventbus` — cursor-numbered, non-blocking in-process pub/sub backbone (`shard:*`, `deal:*`, `hub:*`, `fabric:*`) driving zero-poll SSE & worker wakeups with slow-consumer gap flags
- `internal/core` — canonical hashing (`DSHA256`, `Hash160`), double-SHA-256 Merkle trees, fragment/provenance binary framing, canonical JSON, SSRF-safe HTTP clients, and `SpendGuard` fail-closed broadcast caps
- `internal/store` — pure-Go SQLite (`modernc.org/sqlite`, zero CGO, split single-writer / multi-reader WAL pools) for fragments + FTS5, batch anchors, `nektarr1.*` receipts, citation edges, deals, approvals, payment claims, and KV state
- `internal/wallet` — embedded pure-LightBSV SQLite wallet engine (`bcommon/bwallet`, `bcommon/purse`, `bcommon/mint`, `bcommon/feepolicy`, `bcommon/chainview`, `modernc.org/sqlite` WAL, `DesktopBridge`, `MarketSigner`) with zero GORM or `go-wallet-toolbox` bloat (sole raw private-key custody boundary)
- `internal/contracts` — `//go:embed` Rúnar covenant artifacts (`NektarAnchor`, `DisclosureSale`, `NektarGrothClaim`, `ClaimVerdict`, etc.), locking script codec, full offline SPV `VerifyFragment`, BRC-369 `keyed` paid disclosure, and Gear 2 `BuyGated` atomic settlement
- `internal/zk` — pure-Go `consensys/gnark` BN254 + Poseidon2 Zero-Knowledge engine (`poseidon2` algebraic spine + fixed-depth 20 `ZKTree`, Compact/Volumetric Poseidon2-Duplex `aead`, BabyJubjub EdDSA `clearance`, Gear 1 PLONK circuits `BlindCapsuleSaleCompact/Volumetric`, `AnchoredMembershipAndClearance`, `PrivateDerivation`, Gear 2 5-input `OnChainVerdict` Groth16 + Rúnar SP1 VK exporter, Universal KZG SRS manager, and Phase-2 MPC `ceremony`)
- `internal/chain` — single `Port` over `internal/wallet` (embedded) or `lightwebinc/bcommon/wirewallet` (client) + `overlay-bridge/headers` + `bcommon/publish` + `testchain` with `SpendGuard` atomic reservation enforcement and mainnet `NEKTAR_MAINNET_CONFIRM=I_UNDERSTAND` gate
- `module/` — exported engine-neutral LightBSV overlay host module (`github.com/kryptokrates/nektar/module`) implementing `bcommon/module` (`Mount` + `Restore` + `Replayer`) and `bcommon/termsroute.Front` (`NEKTAR_LISTEN`, `NEKTAR_PRICES`, `NEKTAR_PAYEE_KEY_FILE`)
- `internal/bstack` — canonical CBOR market wire (`[1, "nektar"]`, keys `"record"`/`"fund"`, tag `nk\x02`, magics `nkw\x01`/`nko\x01`/`nka\x01`/`nkr\x01`/`nkb\x01`, 16 static BRC-87 `[a-z_]` topics `tm_nektar_<main|test|reg>_<a..p>`, `KindBox`, `KindBboxRelay`), unified `CarrierPostage` (`bcommon/producer.Trees` + `funding.Tree` + `carrier.SweepAt`), native LightBSV `bbox/boxrec` envelopes + `boxrec.PlainPayment` + `bbr\x01` receipts, `blogs` (`blb\x01`/`bla\x01`) anchored audit streams, `bfinger` (`bfr\x01`/`bf\x01` + `chaintoken.MinedCheck` + `verify.VerifyCarrier`) profile records & tokens, real BRC-167/178 `bstore/backend.Native` + `ChirpHost` (`/chirp/v1/uploads` + `/chirp/v1/{root}/objects/{obj}`), `bsecret` (`ses\x01`/`sep\x01`) vaults + `BorgGroup` BRC-369 epoch sealing, `bweb` (`siterec` `bws\x01`/`bwt\x01` + `challenge`), and `ls_nektar` lookup indexing
- `internal/fabric` — native LightBSV BRC-223 UDP multicast topic interest receiver, `interest-relay`, and `distributor` wired to `EventBus`
- `internal/discovery` — 3-tier LightBSV agent/host discovery (`bdns` `zonerec` chain + RFC 6962 proofs + 2-key `CheckGuard`, `<handle>@nektar.run` BRC-169 `register`/`resolve` + `resolve.CheckHandleCertificate` + `bfinger` `tm_finger`/`ls_finger`, BRC-180 bare-origin `/manifest.json`, `bcommon/hostset.DNS` replica fan-out, and zero-DNS `nektar://pub/<pubkey>@<host>`), `bcommon/knownkeys` TOFU handle pinning synced to `~/.config/metanet/known_keys`, starter postage sponsorship (`POST /v1/postage/sponsor`), BRC-104 `AuthFetch` + BRC-105 + `bcommon/heldpay` paywall client, and BRC-167 `bstore/provider` closure fetching
- `internal/policy` — native AWS Cedar authorizer (`github.com/cedar-policy/cedar-go`) with fail-closed diagnostics, Aho-Corasick + Gitleaks PII/secret scrubber, canonical policy commitments, and bounded level-isolation verification
- `internal/reasoning` — native Google Mangle stratified Datalog (`codeberg.org/TauCeti/mangle-go`), claim grounding (quote + ground-atom Mangle + overlap-checked quote-backed synthesis), bi-temporal AORG, `nektarr1.*` receipts, and §16 delegations
- `internal/memrepo` — Git-compatible content-addressed Memory DAG objects (`CommitObject`, `TreeObject`, `BlobObject`), invertible delta revisions (`DeltaPatch`), lazy pure-Go `go-git/v5` projection/diff/blame/line-level diff3 merge, `.nkt` CHIRP Memory Capsule codec & offline SPV verifier, and `.git` workspace checkout
- `internal/memory` — unified `NektarMemory` domain service (`Remember`, `Forget`, `AnchorShard`, `ReconcilePendingAnchors`, `Recall` via deterministic SQLite FTS5 + Okapi BM25 + Mangle + Knowledge DAG + local-first private-safe neural HNSW via `nektar embed setup`, `StartEmbeddingSupervisor` resumable background backfill, `Prove`, `EvaluateSellableFragment`, `GroundedAnswer`, `VerifyReceipt`, `OnRevision`, LightBSV `blogs` audit streams, Git-native Memory CRUD/merge/branch/tag/bisect/capsule export-import, CHIRP shard packs)
- `internal/spendpolicy` — tamper-evident operator spending policy engine with atomic reservations (`ReserveSpendAtomic`) and fail-closed `KILL` switch
- `internal/market` — deterministic bps offer ranking, single consolidated SQLite deal & outbox engine (`nektar.sqlite` — `ExecuteBuyerDealDirect`, `HandlePurchase`, `ReconcileObligations`, `deliver_purchase`, `bbox_outbox`, and event-driven `standing_orders`), zero-URL NAT WASM Boxes (`KindBox` + `boxrec.PlainPayment`), 0-conf ECIES carrier fallback (`KindBboxRelay`), hedged HRW multi-Hub failover (`sony/gobreaker/v2`), `interest-relay` + adaptive free `POST /lookup` wakeups, `tm_bbox_<office>` NAT relay + `bbr\x01` receipt retirement, and atomic single/multi-payee BRC-29 + BRC-369 knowledge trades
- `internal/hub` — cross-platform (Linux/macOS/Windows) pure bare-origin LightBSV Go Overlay Host (`go-overlay-services` `Engine` + `overlay-engine/pkg/{module,store}` + `overlay-bridge/pkg/spv`) mounting `module/` (`tm_nektar_<net>_<a..p>` + `ls_nektar`) alongside Lightweb's Go modules (`bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`, `bdns`, `bweb`), stock `bcommon/termsroute` paywalls, BRC-88 GASP + `module.Replayer` repair (`OVERLAY_GASP_PEERS`), and root BRC-180 `/manifest.json`
- `internal/server` — official `modelcontextprotocol/go-sdk` stdio + Streamable HTTP `/mcp`, SEP-1865 MCP Apps (`ui://nektar/*`), REST API, A2A (`/.well-known/agent.json`, `/a2a`), Svelte 5 dashboard + `#nektarr1.*` fragment verifier + loopback `bweb check` (`/v1/check`, `/v1/advertised`), `bsecret://` L0 sentence-streaming SSE OpenAI/Anthropic LLM memory proxy + Vault KV v2 API, `bstore/auth104` + BRC-105/402 (`bcommon/acceptance` + `bcommon/payee`) single/multi-payee BRC-29 gate, `POST /v1/postage/sponsor` PoW starter postage, `/.well-known/metanet-handles/{register,resolve}`, and authenticated `/v1/metrics`
- `internal/dock` — zero-clobbering L0–L3 docking engine for Claude Code, Hermes Agent, OpenAI Codex CLI, OpenAI SDK/Responses, Antigravity, Open WebUI, Postman, Roo Code, OpenClaw, Cursor, VS Code, Windsurf, Zed, Cline, Continue, OpenCode, Gemini CLI, Goose, and Claude Desktop
- `internal/backup` — streamed `O(1 MiB)` 1 MiB chunked AES-256-GCM (`NKTBAK02`) + BRC-42 WAL-safe backups (with network header guard + optional Argon2id identity sealing) over `LocalDirSink` or content-addressed LightBSV `bstore` + `bcommon/chirp` (`BstoreSink`) covering `nektar.sqlite`, `wallet/wallet.sqlite`, `bstore/`, `NETWORK`, `hub_host/`, `spend-guard.json`, and `client-txs/`
- `internal/autonomy` — consensus BSV PoW `MedianTimePast`/tip clock-drift (zero SNTP side-channels) & spend-anomaly safety watchdog and autonomous runtime supervision
- `internal/codeindex` — pure-Go Tree-sitter (`gotreesitter`) workspace watcher & AST symbol pinning into private `repo-*` shards
- `internal/distill` — idle PII-scrubbing memory distillation and dynamic synthesis helpers
- `internal/ingest` — SingularGrit-compliant universal file/vault/codebase/URL ingestion with ~400-word structural chunking, 1:1 Git `TreeObject` paths, `--dry-run` blast guards, and Docked-AI `pendingRichFiles` handoff
- `internal/jev` & `internal/jevgraph` — semantic offer/want matching, ontology alignment, and MPE knowledge-graph extraction
- `internal/lattice` — cryptographic clearance lattice sealing over pure LightBSV `bbox/boxrec` envelopes and capability verification
- `internal/nmu` — NMU-1 standardized unit pricing, grade classification, and authenticated feed framing
- `internal/reputation` — 6D ontology-scoped reputation attestations and Personalized EigenTrust scoring
- `internal/sandbox` — pure-Go `wazero` WebAssembly sandbox, zero-dep JSON Schema + anchored Go-RE2 I/O enforcement, and signed Box Receipts (`nektarx1.*`)
- `internal/tee` — pure-Go AMD SEV-SNP enclave attestation (`google/go-sev-guest`), ephemeral in-RAM `EnclaveVault`, atomic `nkr1` `OP_RETURN` remittance codec, and cross-OS simulator
- `internal/e2e` — multi-node end-to-end integration and sustained scale test suites
- `cmd/nektar` — single static zero-CGO binary CLI with 13 canonical MECE root commands (`up`, `down`, `status`, `doctor`, `mem`, `market`, `box`, `verify`, `hub`, `wallet`, `handle`, `dock`, `ops` + silent compatibility aliases `mcp`, `hook`, `serve`, `service`, `version`), unified `kardianos/service` supervision, OS advisory instance locking, and zero external sidecar dependencies

## Key Custody (`NEKTAR_WALLET`)

- **`embedded` (non-sticky default):** `internal/wallet` pure-LightBSV BRC-100 SQLite wallet engine (`bcommon/bwallet` + `bcommon/purse` + `bcommon/mint` backed by `NEKTAR_DATA_DIR/wallet/wallet.sqlite`, BRC-43/BRC-29 key derivation, `DesktopBridge` 1-click top-up/sweep when `:3321` is open on the matching network, and ARC/BEEF broadcast reconciliation). Raw private keys never leave `internal/wallet`.
- **`client` (explicit opt-in via `--wallet client` / `NEKTAR_WALLET=client`):** `lightwebinc/bcommon/wirewallet` over loopback `http://127.0.0.1:3321` (BSV Desktop / Metanet Desktop) verified against `GetNetwork == cfg.Network` and guarded by `SpendGuard`. Refused on `memory`/`regtest`.

## Honesty Rule

Proofs establish **recorded + unaltered + derivable** — never that a memory's content is true, and model identity is _declared_, not zkML-proven. Never omit `TruthNote` or emit a receipt footer for ungrounded answers.
