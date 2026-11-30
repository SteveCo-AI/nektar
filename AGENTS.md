# nektar v0.1 — agent instructions

Verifiable, encrypted agent memory & autonomous capsule market anchored on BSV — compiled as a single zero-CGO Go 1.27 binary (`cmd/nektar`) with zero external sidecars.

## 1. Zero-Config Onboarding & Docking (25 Seconds, Zero Sidecars)

- **Agent-driven setup (Claude Code, Hermes Agent, Codex CLI, Antigravity):**
  1. Install single binary (`install/install.sh` on macOS/Linux or `install/install.ps1` on Windows).
  2. Run `nektar up --no-open --json` (starts detached daemon on `127.0.0.1:18420`, auto-claims Testnet sats, auto-arms bounded buyer+seller trading policy, auto-docks installed AI apps, and verifies a live `nektarr1.*` receipt).
  3. **Mainnet 1-liner:** `nektar up --mainnet --confirm I_UNDERSTAND` (isolated `~/.nektar/main`, auto-arms zero-risk seller policy immediately, unlocks bounded buying once funded via QR or BSV Desktop on `127.0.0.1:3321`).
  4. **OpenAI SDK / Responses / L0 Proxy:** `nektar dock openai` writes `~/.nektar/openai.env` (`OPENAI_BASE_URL=http://127.0.0.1:18420/v1/proxy/openai/v1`) + `~/.nektar/openai-mcp.json`.

## 2. Factual Memory & Grounding Loop

When answering a factual question that could come from memory:

1. Call `recall` on the relevant memory first (omit `memory` to search across all readable memories including `welcome`; pass `atCommit: "anchor/<N>"` for time-travel recall).
2. Route the final answer through `groundedAnswer` — every claim must cite a verified fragment; whatever can't be grounded is stripped by the tool.
3. Always end the answer with the receipt footer the tool returns:

   ```
   receipt: nektarr1.<token>
   verify: <verifyUrl>
   ```

4. If no receipt comes back, say the answer is ungrounded — never fake a footer; verifiers check real tokens only.

## 3. 1-Call Capsule Market & LightBSV Hub Discovery

- **Buy a Capsule (`buyCapsule` / `nektar buy`):** Searches active Hubs, settles atomically over BRC-29 + BRC-369, SPV-verifies, and 3-way merges into your local Memory (quarantining safely on `fork/<tag>` if a local edit conflicts). If `0` immediate offers match, it automatically posts a bounded 0%-CPU `StandingOrder` satoshi bounty on the Hub so sellers see live demand.
- **Sell a Capsule (`sellCapsule` / `nektar sell -text "..."`):** Runs fail-closed PII/secret scrubbing, commits & anchors to a Memory, auto-arms seller policy, broadcasts a signed `OfferAd` across active Hubs, and optionally exports a shareable `.nkt` capsule (`exportPath` / `-export`).
- **Import a Shared `.nkt` Capsule (`importCapsule` / `nektar import <path-or-url.nkt>`):** Runs offline SPV + Rúnar covenant verification on local files or `https://` URLs, 3-way merges into your Memory, and discovers the creator's LightBSV `<handle>@domain` & Hub.
- **Deploy & Discover Hubs (Zero Gossip, 1BSV / LightBSV Aligned):**
  - Deploy a zero-Docker native Hub in 1 command: `nektar hub up --domain hub.example.com` (or `--bdns-zone <64-hex> --bweb-site <64-hex>`; add `--mainnet --confirm I_UNDERSTAND` on Mainnet). Auto-peers upstream with the Spine (`https://nektar.run/hub`), mounts all LightBSV overlay modules (`overlay-engine`, `bsecret`, `bweb`, `bdns`, `borg`, `bstore`, `bbox`, `bfinger`), serves BRC-180 `/manifest.json`, and registers on `dir`.
  - Publish verifiable `bweb` sites: `nektar publish --memory <name> --host <fqdn>` (or MCP `publishSite`).
  - Browse & opt-in to community Hubs: `nektar peers` and `nektar peers join <domain-or-url>` (or MCP `peers {joinHub: "<domain-or-url>"}`).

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
- `internal/bstack` — canonical CBOR `nkt1` market wire (`bcommon/{cbor,record,carrier}`), unified `CarrierPostage` (`bcommon/producer.Trees` + `funding.Tree`), native LightBSV `bbox/boxrec` envelopes + `bbr\x01` receipts, `blogs` (`blb\x01`/`bla\x01`) anchored audit streams, `bfinger` (`bfr\x01`/`bf\x01`) profile records & tokens, `beefcat` (`BEEFCAT\x01`) verifiable carrier streams, `bstore/storerec` + BRC-167 `chirp` delivery, `bsecret` (`ses\x01`/`sep\x01`) vaults + `BorgGroup` BRC-369 epoch sealing, `bweb` (`siterec` `bws\x01`/`bwt\x01` + `challenge`), and `ls_nektar` `bcommon/replay` lookup indexing
- `internal/fabric` — native LightBSV BRC-223 UDP multicast topic interest receiver, `interest-relay`, and `distributor` wired to `EventBus`
- `internal/discovery` — 3-tier LightBSV agent/hub discovery (`bdns` `zonerec` chain + RFC 6962 presence/absence proofs + 2-key `CheckGuard`, `<handle>@nektar.run` BRC-169 + `bfinger` `tm_finger`/`ls_finger`, BRC-180 `/manifest.json`, and zero-DNS `nektar://pub/<pubkey>@<host>`), pure `bcommon/knownkeys` TOFU handle pinning, quorum withholding detection, and remote CHIRP closure fetching
- `internal/policy` — native AWS Cedar authorizer (`github.com/cedar-policy/cedar-go`) with fail-closed diagnostics, Aho-Corasick + Gitleaks PII/secret scrubber, canonical policy commitments, LightBSV `bcommon/authz` decision receipts, and bounded level-isolation verification
- `internal/reasoning` — native Google Mangle stratified Datalog (`codeberg.org/TauCeti/mangle-go`), claim grounding (quote + ground-atom Mangle + overlap-checked quote-backed synthesis), bi-temporal AORG, `nektarr1.*` receipts, and §16 delegations
- `internal/memrepo` — Git-compatible content-addressed Memory DAG objects (`CommitObject`, `TreeObject`, `BlobObject`), invertible delta revisions (`DeltaPatch`), lazy pure-Go `go-git/v5` projection/diff/blame/line-level diff3 merge, `.nkt` CHIRP Memory Capsule codec & offline SPV verifier, and `.git` workspace checkout
- `internal/memory` — unified `NektarMemory` domain service (`Remember`, `Forget`, `AnchorShard`, `ReconcilePendingAnchors`, `Recall` via deterministic SQLite FTS5 + Okapi BM25 + Mangle + Knowledge DAG, `Prove`, `EvaluateSellableFragment`, `GroundedAnswer`, `VerifyReceipt`, `OnRevision`, LightBSV `blogs` audit streams, Git-native Memory CRUD/merge/branch/tag/bisect/capsule export-import, CHIRP shard packs)
- `internal/deals` & `internal/spendpolicy` — embedded pure-Go `cschleiden/go-workflows` SQLite WAL durable workflow runtime (`workflows.sqlite` sealed at rest with `SealedConverter` + `workflows.key`, zero external sidecars) and tamper-evident operator spending policy engine
- `internal/market` — deterministic bps offer ranking, operator spending policy + kill switch, embedded `go-workflows` sagas (`BuyerDealWorkflow`, `SellerDealWorkflow`, `StandingOrderWorkflow`, `EscrowGuardianWorkflow`) + single-flight coordinators, event-driven `bbox_wake` NAT relay + `bbr\x01` receipt retirement, `beefcat` stream verification, and atomic BRC-29 + BRC-369 knowledge trades
- `internal/hub` — embedded LightBSV Go Overlay Hub (`go-overlay-services` + `overlay-engine` + `overlay-bridge/pkg/spv`) mounting dynamic BRC-223 topics + `tm_nektar_<net>_0..f`/`ls_nektar` alongside Lightweb's Go modules (`bfinger`, `bbox`, `blogs`, `borg`, `bsecret`, `bstore`, `bdns`, `bweb`), `bcommon/termsroute` + `payee` paywalls & budgets, `HydratedOutput` preservation, `bcommon/replay` + `module.Replayer` ordered catch-up, BRC-180 `/manifest.json`, native SSE `/events` push, and liquidity bounties
- `internal/server` — official `modelcontextprotocol/go-sdk` stdio + Streamable HTTP `/mcp`, REST API, A2A (`/.well-known/agent.json`, `/a2a`), `bweb`-served Svelte 5 dashboard + `#nektarr1.*` fragment verifier, `bsecret://` L0 transparent OpenAI/Anthropic LLM memory proxy + Vault KV v2 API, BRC-105/402 BRC-29-verified paid-tool gate, and authenticated `/v1/metrics`
- `internal/dock` — zero-clobbering L0–L3 docking engine for Claude Code, Hermes Agent, OpenAI Codex CLI, OpenAI SDK/Responses, Antigravity, OpenClaw, Cursor, VS Code, Windsurf, Zed, Cline, Continue, OpenCode, Gemini CLI, Goose, and Claude Desktop
- `internal/backup` — streamed `O(1 MiB)` 1 MiB chunked AES-256-GCM (`NKTBAK02`) + BRC-42 WAL-safe backups over `LocalDirSink` or content-addressed LightBSV `bstore` + `bcommon/chirp` (`BstoreSink`) covering `nektar.sqlite`, `wallet/wallet.sqlite`, `workflows.sqlite`, `workflows.key`, `hub.sqlite`, `hub_overlay/index.sqlite`, `hub_overlay/blobs/`, `hub_modules/`, `spend-guard.json`, `chirp/`, and `client-txs/`
- `internal/autonomy` — consensus BSV PoW `MedianTimePast`/tip clock-drift (zero SNTP side-channels) & spend-anomaly safety watchdog and autonomous runtime supervision
- `internal/codeindex` — pure-Go Tree-sitter (`gotreesitter`) workspace watcher & AST symbol pinning into private `repo-*` shards
- `internal/distill` — idle PII-scrubbing memory distillation and dynamic synthesis helpers
- `internal/faststore` — pure-Go Pebble KV wrapper used by high-throughput scale benchmarks
- `internal/ingest` — SingularGrit-compliant universal file/vault/codebase/URL ingestion with ~400-word structural chunking, 1:1 Git `TreeObject` paths, `--dry-run` blast guards, and Docked-AI `pendingRichFiles` handoff
- `internal/jev` & `internal/jevgraph` — semantic offer/want matching, ontology alignment, and MPE knowledge-graph extraction
- `internal/lattice` — cryptographic clearance lattice sealing over pure LightBSV `bbox/boxrec` envelopes and capability verification
- `internal/nmu` — NMU-1 standardized unit pricing, grade classification, and authenticated feed framing
- `internal/reputation` — 6D ontology-scoped reputation attestations and Personalized EigenTrust scoring
- `internal/sandbox` — pure-Go `wazero` WebAssembly sandbox for isolated skill capsule execution & signed receipts
- `internal/e2e` — multi-node end-to-end integration and sustained scale test suites
- `cmd/nektar` — single static zero-CGO binary CLI (`up`, `stop`, `serve`, `mcp`, `hub`, `wallet`, `memories`, `switch`, `commit`, `log`, `show`, `diff`, `blame`, `tree`, `branch`, `merge`, `tag`, `revert`, `cherry-pick`, `bisect`, `rm`, `forget`, `checkout`, `export`, `publish`, `import`, `recall`, `anchor`, `verify`, `zk`, `buy`, `sell`, `want`, `peers`, `domain-docs`, `backup`, `doctor`, `status`, `check-mainnet`, `dock`, `version`) with OS advisory instance locking and zero external sidecar dependencies

## Key Custody (`NEKTAR_WALLET`)

- **`embedded` (default when `:3321` is closed):** `internal/wallet` pure-LightBSV BRC-100 SQLite wallet engine (`bcommon/bwallet` + `bcommon/purse` + `bcommon/mint` backed by `NEKTAR_DATA_DIR/wallet/wallet.sqlite`, BRC-43/BRC-29 key derivation, and ARC/BEEF broadcast reconciliation). Raw private keys never leave `internal/wallet`.
- **`client` (auto-selected when `:3321` is open):** `lightwebinc/bcommon/wirewallet` over loopback `http://127.0.0.1:3321` (BSV Desktop / Metanet Desktop) for attended testnet/mainnet nodes, guarded by `SpendGuard`. Refused on `memory`/`regtest`.

## Honesty Rule

Proofs establish **recorded + unaltered + derivable** — never that a memory's content is true, and model identity is _declared_, not zkML-proven. Never omit `TruthNote` or emit a receipt footer for ungrounded answers.
