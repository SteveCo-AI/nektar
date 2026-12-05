package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kryptokrates/nektar/internal/autonomy"
	"github.com/kryptokrates/nektar/internal/backup"
	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/hub"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
)

// ToolSpec describes one unified tool exposed across MCP, POST /v1/tools/{name}, GET /v1/tools, and A2A.
type ToolSpec struct {
	Name        string `json:"name"`
	Profile     string `json:"profile"` // agent | operator
	Description string `json:"description"`
}

// Toolbox is the single source of truth backing MCP stdio/HTTP, REST /v1/tools/{name}, and A2A.
type Toolbox struct {
	mem             *memory.Service
	mkt             *market.Engine
	broker          *market.Broker
	disc            *discovery.Service
	hubNode         *hub.Node
	watchdog        *autonomy.Watchdog
	backupMgr       *backup.Manager
	xray            *XRayTracker
	profile         string // "agent" (focused 10-tool default) | "operator" (all 18 tools)
	httpClient      *http.Client
	dataDir         string
	sessionAudit    *bstack.SessionAuditWriter
	workflowMu      sync.RWMutex
	workflowAliveFn func() bool
}

func NewToolbox(mem *memory.Service, mkt *market.Engine, broker *market.Broker, disc *discovery.Service, hubNode *hub.Node, profile string) *Toolbox {
	if profile == "" {
		profile = "operator"
	}
	if disc == nil && broker != nil {
		disc = broker.Discovery()
	}
	netName := ""
	if mem != nil && mem.Chain() != nil {
		netName = mem.Chain().Network()
	}
	return &Toolbox{
		mem:        mem,
		mkt:        mkt,
		broker:     broker,
		disc:       disc,
		hubNode:    hubNode,
		xray:       newXRayTracker(),
		profile:    strings.ToLower(strings.TrimSpace(profile)),
		httpClient: core.SafeHTTPClientForNetwork(netName, 15*time.Second),
	}
}

func (tb *Toolbox) Profile() string { return tb.profile }

// SetDataDir records the active profile dataDir on Toolbox.
func (tb *Toolbox) SetDataDir(dir string) {
	tb.workflowMu.Lock()
	tb.dataDir = dir
	tb.workflowMu.Unlock()
}

// SetSessionAudit attaches the verifiable LightBSV blogs SessionAuditWriter.
func (tb *Toolbox) SetSessionAudit(w *bstack.SessionAuditWriter) {
	tb.workflowMu.Lock()
	tb.sessionAudit = w
	tb.workflowMu.Unlock()
}

// SetWorkflowLiveness registers a liveness probe for the embedded go-workflows runtime.
func (tb *Toolbox) SetWorkflowLiveness(aliveFn func() bool) {
	tb.workflowMu.Lock()
	tb.workflowAliveFn = aliveFn
	tb.workflowMu.Unlock()
}

// SetWatchdog attaches the autonomy clock-skew & spend-breaker Watchdog for doctor diagnostics.
func (tb *Toolbox) SetWatchdog(w *autonomy.Watchdog) {
	tb.workflowMu.Lock()
	tb.watchdog = w
	tb.workflowMu.Unlock()
}

func (tb *Toolbox) currentWatchdog() *autonomy.Watchdog {
	tb.workflowMu.RLock()
	w := tb.watchdog
	tb.workflowMu.RUnlock()
	if w == nil && tb.broker != nil {
		return tb.broker.Watchdog()
	}
	return w
}

// SetBackup attaches the encrypted backup manager for doctor diagnostics.
func (tb *Toolbox) SetBackup(b *backup.Manager) {
	tb.workflowMu.Lock()
	tb.backupMgr = b
	tb.workflowMu.Unlock()
}

func (tb *Toolbox) currentBackup() *backup.Manager {
	tb.workflowMu.RLock()
	b := tb.backupMgr
	tb.workflowMu.RUnlock()
	return b
}

func (tb *Toolbox) isWorkflowAlive() bool {
	tb.workflowMu.RLock()
	fn := tb.workflowAliveFn
	tb.workflowMu.RUnlock()
	return fn == nil || fn()
}

// ListTools returns the catalog visible to the active tool profile.
func (tb *Toolbox) ListTools() []ToolSpec {
	all := []ToolSpec{
		// Core 10-tool agent profile (default cognitive-load budget):
		{Name: "remember", Profile: "agent", Description: "Commit a provenance-signed memory fragment into a shard with optional NMU-1 freshness/rights metadata, BRC-369 Borg group encryption, and/or BSV anchoring."},
		{Name: "recall", Profile: "agent", Description: "Recall active, Cedar-authorized, Borg-decrypted fragments. Omit shard to recall across all non-system shards."},
		{Name: "forget", Profile: "agent", Description: "Shred local plaintext/ciphertext of a fragment while preserving its on-chain Merkle commitment."},
		{Name: "groundedAnswer", Profile: "agent", Description: "Verify claims against cited memory fragments (quote + Google Mangle Datalog), strip hallucinations, commit a receipt (with optional privateMode:true BN254 PLONK ZKAttestation), and return the nektarr1.* verification footer."},
		{Name: "runPipeline", Profile: "agent", Description: "Chain verified Memory Recall -> WASM Box execution (local or remote pay-per-call nektarx1.*) -> GroundedAnswer into a single composite offline-verifiable nektarr1.* receipt."},
		{Name: "verifyReceipt", Profile: "agent", Description: "Verify a nektarr1.* receipt token, its §16 delegations, any BN254 PLONK ZKAttestation, and the SPV settlement status of every cited fragment."},
		{Name: "proveZK", Profile: "agent", Description: "Generate a BN254 PLONK zero-knowledge membership + clearance proof against an anchored batch ZKRoot (or inspect live ZK engine status with mode: 'status')."},
		{Name: "searchMarket", Profile: "agent", Description: "Zero-spend read-only ranked search across active Hubs for Capsule offers (with SPV trust badges & deterministic bps ranking breakdowns), local & remote WASM Boxes, and active Standing Orders."},
		{Name: "buyCapsule", Profile: "agent", Description: "1-call capsule purchase across active Hubs: SPV-verifies and imports into your local Memory Repo, or automatically posts a bounded 0%-CPU StandingOrder satoshi bounty if 0 offers match yet."},
		{Name: "sellCapsule", Profile: "agent", Description: "1-call capsule publish & sell: scrubs PII/secrets fail-closed, commits & anchors to Memory Repo, auto-arms seller policy, broadcasts OfferAd to Hubs, and optionally exports a shareable .nkt capsule."},
		{Name: "importCapsule", Profile: "agent", Description: "1-call SPV-verified import of a portable .nkt Memory Capsule from a local file path, https:// URL, or chirp:// URI, discovering the creator's LightBSV handle & Hub."},
		{Name: "ingest", Profile: "agent", Description: "Universal SingularGrit folder/vault/file/URL ingestion: chunks UTF-8/Markdown/code/HTML into ~400-word HNSW sections with 1:1 Git TreeObject paths, queues PDFs/images/Office docs in pendingRichFiles for Docked-AI extraction via extractedDocs, skips unchanged files by SHA-256, links edits via Supersedes, batch-anchors in 1 tx, and optionally publishes a scrubbed market capsule (sell: true)."},
		{Name: "want", Profile: "agent", Description: "Low-level market buy query over BSV AtomicBEEF + BRC-369 keyed disclosure (prefer `buyCapsule` for 1-call capsule buying + automatic bounty fallback)."},
		{Name: "watchKnowledge", Profile: "agent", Description: "Create, list, live-steer, or cancel durable 0%-CPU StandingOrders (Limit-Orders for Knowledge) that auto-buy when a matching seller arrives."},
		{Name: "sell", Profile: "agent", Description: "Arm an already-committed local memory shard for multi-mode NMU-1 selling (prefer `sellCapsule` for 1-call scrub + commit + anchor + list + .nkt export)."},
		{Name: "marketContract", Profile: "agent", Description: "Inspect the live NMU-1 Commodity Ticker (sats/triple by ontology, grade, and pricing mode) or manage paid shard feed subscriptions (action: ticker|subscriptions|revokeSubscription)."},
		{Name: "deals", Profile: "agent", Description: "List persisted market deals, pending operator approvals, verified seller reputation, and network liquidity metrics."},
		{Name: "walletStatus", Profile: "agent", Description: "Inspect active network profile (Testnet vs Mainnet), live satoshi balance, pre-split UTXO fuel pool, SpendGuard caps, KILL switch state, and pending approval count."},
		{Name: "fund", Profile: "agent", Description: "Show wallet funding address, satoshi balance, UTXO count, SpendGuard caps, and optionally request a testnet faucet drip."},
		{Name: "doctor", Profile: "agent", Description: "Run a complete self-diagnosis (SQLite, wallet, hosts, peers, policies, SSE vs poll health, welcome shard) with exact next steps."},
		{Name: "peers", Profile: "agent", Description: "Discover and list signature-verified peers, bfinger handles, sell domains, advertised CHIRP packs, and Hub bounties."},
		{Name: "handle", Profile: "agent", Description: "Claim, inspect, or resolve a human-readable LightBSV `<handle>@nektar.run` identity via `bfinger` + BRC-169 (`action: \"claim\"|\"show\"|\"resolve\"`)."},
		// Operator / advanced profile tools:
		{Name: "anchor", Profile: "operator", Description: "Anchor all unanchored fragments in a shard onto BSV via the NektarAnchor Rúnar covenant (guarded by SpendGuard)."},
		{Name: "prove", Profile: "operator", Description: "Build a self-contained SPV ProofBundle (Merkle path + NektarAnchor BEEF/BUMP) and verify it offline against headers."},
		{Name: "borgGroup", Profile: "operator", Description: "Manage Borg access groups and BRC-369 epoch key rotation (create, add, revoke, get)."},
		{Name: "exportPack", Profile: "operator", Description: "Export a shard and its anchor proofs as a verified BRC-167 CHIRP closure."},
		{Name: "importPack", Profile: "operator", Description: "Import and verify a local or remote BRC-167 CHIRP shard pack closure into a local shard."},
		{Name: "memory", Profile: "agent", Description: "Git-compatible versioned Memory operations anchored via strict BSV NektarAnchor UTXO lineage (action: list|log|show|tree|read|diff|blame|verify|commit|rm|branch|fork|merge|cherryPick|revert|tag|bisect|export|import|prove|rotate)."},
		{Name: "ontology", Profile: "agent", Description: "Manage committed domain TBox ontologies (ont-<domain>), cross-ontology Bridge Shards, bounded JevGraph ABox extraction, and Mangle-gated edge review (action: init|list|show|validate|extract|edges|review|align)."},
		{Name: "lineage", Profile: "agent", Description: "Inspect the verified cryptographic Knowledge DAG (ancestors, descendants, signed refinement/supersedes edges, and modality) for a fragment."},
		{Name: "watchWorkspace", Profile: "agent", Description: "Index and watch a local git repository with pure-Go Tree-sitter into a private local-only repo-* shard with Two-Tier Merkle Automaton AST drift detection."},
		{Name: "pinMemoryToSymbol", Profile: "agent", Description: "Bind an existing memory fragment (shard, seq) to a repository AST symbol hash so future git commits that change that symbol emit signed supersession transitions."},
		{Name: "listBoxes", Profile: "agent", Description: "List verified Active .nkt WebAssembly boxes stored in local Memory Repos (tier, author, SHA-256, requested Cedar capabilities)."},
		{Name: "runBox", Profile: "agent", Description: "Execute a verified local Active .nkt WebAssembly box inside Nektar's pure-Go wazero sandbox under live Cedar capability policy and return a signed nektarx1.* ExecutionReceipt."},
		{Name: "publishBox", Profile: "agent", Description: "Seal and publish a Pay-Per-Call Tier-0 WebAssembly blackbox (hosted HTTP 402, AMD SEV-SNP tee-only, or both) with Go-RE2 and JSON Schema contracts."},
		{Name: "callBox", Profile: "agent", Description: "Invoke a Pay-Per-Call WebAssembly blackbox over AMD SEV-SNP Buyer-TEE or zero-hardware HTTP 402 and verify its signed nektarx1.* receipt."},
		{Name: "_app_network_profile", Profile: "agent", Description: "Internal SEP-1865 Wallet Switchboard profile snapshot."},
		{Name: "_app_switch_network", Profile: "agent", Description: "Internal SEP-1865 Wallet Switchboard 1-toggle profile switcher."},
		{Name: "_app_update_spendguard", Profile: "agent", Description: "Internal SEP-1865 Wallet Switchboard live SpendGuard slider updater."},
		{Name: "_app_list_approvals", Profile: "agent", Description: "Internal SEP-1865 Wallet Switchboard pending SpendPolicy approvals snapshot."},
		{Name: "_app_decide_approval", Profile: "agent", Description: "Internal SEP-1865 Wallet Switchboard nonce-guarded 1-click SpendPolicy approval / KILL switch action."},
		{Name: "_app_contradict", Profile: "agent", Description: "Internal SEP-1865 Provenance Inspector 1-click RefinementContradicts edge emitter."},
		{Name: "commitOntology", Profile: "operator", Description: "Compile and commit DL-Lite / OWL 2 RL / deontic axioms into the immutable __ontology__ shard (Memory as Law)."},
		{Name: "provisionClearance", Profile: "operator", Description: "Provision a downward-only CLKA clearance bundle (+ public manifest, optionally ECDH-sealed to a recipient pubkey) for a shard."},
		{Name: "rotateLattice", Profile: "operator", Description: "Rotate a shard's CLKA encryption epoch for forward secrecy (revoking prior-epoch clearances for future writes)."},
		{Name: "compactProve", Profile: "operator", Description: "Build and SPV-verify an O(log N) MMR CompactProofBundle proving a fragment against the shard's head NektarAnchor UTXO."},
		{Name: "consistencyProof", Profile: "operator", Description: "Build an O(log N) MMR consistency proof proving anchor batch fromN is an unaltered prefix of batch toN."},
		{Name: "authorize", Profile: "operator", Description: "Evaluate the active native Cedar policy set for a principal, action, and resource."},
		{Name: "publishSite", Profile: "operator", Description: "Publish a Nektar Memory tree or static directory as a verifiable LightBSV bweb site (bws\\x01) backed by bstore, returning its siteId, tm_bweb_<56hex> topic, and bdns _bweb TXT binding."},
		{Name: "status", Profile: "operator", Description: "Return Nektar v0.1 node status: identity, network, wallet balance, shards, SpendGuard, policy hash, and market deals."},
	}
	if tb.profile == "agent" {
		out := make([]ToolSpec, 0, 14)
		for _, t := range all {
			if t.Profile == "agent" {
				out = append(out, t)
			}
		}
		return out
	}
	return all
}

// IsAllowedTool reports whether tool name is permitted under the active tool profile.
func (tb *Toolbox) IsAllowedTool(name string) bool {
	if name == "repo" {
		name = "memory"
	}
	if strings.HasPrefix(name, "_app_") {
		return true
	}
	for _, t := range tb.ListTools() {
		if t.Name == name {
			return true
		}
	}
	return false
}

func callTypedTool[In any, Out any](ctx context.Context, rawArgs json.RawMessage, fn func(context.Context, In) (Out, error)) (any, error) {
	var in In
	if err := json.Unmarshal(rawArgs, &in); err != nil {
		return nil, err
	}
	return fn(ctx, in)
}

func (tb *Toolbox) toolHandlers() map[string]func(context.Context, json.RawMessage) (any, error) {
	return map[string]func(context.Context, json.RawMessage) (any, error){
		"remember":       tb.callRememberTool,
		"recall":         tb.callRecallTool,
		"forget":         tb.callForgetTool,
		"groundedAnswer": tb.callGroundedAnswerTool,
		"runPipeline":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRunPipeline) },
		"verifyReceipt":  tb.callVerifyReceiptTool,
		"proveZK":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecProveZK) },
		"searchMarket":   func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSearchMarket) },
		"buyCapsule":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecBuyCapsule) },
		"sellCapsule":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSellCapsule) },
		"importCapsule":  func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecImportCapsule) },
		"ingest":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecIngest) },
		"want":           tb.callWantTool,
		"watchKnowledge": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecWatchKnowledge) },
		"sell":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSell) },
		"marketContract": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecMarketContract) },
		"deals":          func(ctx context.Context, _ json.RawMessage) (any, error) { return tb.ExecDeals(ctx), nil },
		"walletStatus":   func(ctx context.Context, _ json.RawMessage) (any, error) { return tb.ExecWalletStatus(ctx), nil },
		"fund":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecFund) },
		"doctor":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecDoctorWithInput) },
		"peers":          func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPeersWithInput) },
		"handle":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecHandle) },
		"anchor":         tb.callAnchorTool,
		"prove":          tb.callProveTool,
		"borgGroup":      func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecBorgGroupCtx) },
		"exportPack":     tb.callExportPackTool,
		"importPack":     tb.callImportPackTool,
		"authorize":      tb.callAuthorizeTool,
		"status":         func(ctx context.Context, _ json.RawMessage) (any, error) { return BuildStatus(ctx, tb.mem, tb.mkt), nil },
		"memory":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRepo) },
		"repo":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRepo) },
		"ontology":       func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecOntology) },
		"lineage":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecLineage) },
		"watchWorkspace":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecWatchWorkspace) },
		"pinMemoryToSymbol": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPinMemoryToSymbol) },
		"listBoxes":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecListSkills) },
		"runBox":            func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRunSkill) },
		"publishBox":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPublishSkill) },
		"callBox":           func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCallSkill) },
		"listSkills":        func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecListSkills) },
		"runSkill":          func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRunSkill) },
		"publishSkill":      func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPublishSkill) },
		"callSkill":         func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCallSkill) },
		"commitOntology": func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCommitOntology) },
		"provisionClearance": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecProvisionClearance)
		},
		"rotateLattice":    func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecRotateLattice) },
		"compactProve":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecCompactProve) },
		"consistencyProof":     func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecConsistencyProof) },
		"publishSite":          func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecPublishSite) },
		"_app_network_profile": func(ctx context.Context, _ json.RawMessage) (any, error) { return tb.BuildNetworkProfile(ctx), nil },
		"_app_switch_network":  func(ctx context.Context, raw json.RawMessage) (any, error) { return callTypedTool(ctx, raw, tb.ExecSwitchNetwork) },
		"_app_update_spendguard": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecUpdateSpendGuard)
		},
		"_app_list_approvals": func(ctx context.Context, _ json.RawMessage) (any, error) {
			return tb.ExecListApprovals(ctx)
		},
		"_app_decide_approval": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecDecideApproval)
		},
		"_app_contradict": func(ctx context.Context, raw json.RawMessage) (any, error) {
			return callTypedTool(ctx, raw, tb.ExecFeedbackContradicts)
		},
	}
}

// Call executes any tool by name from raw JSON args (used identically by HTTP /v1/tools/{name}, A2A, and CLI).
func (tb *Toolbox) Call(ctx context.Context, name string, rawArgs json.RawMessage) (any, error) {
	cc := CallerContextFor(ctx, policy.Principal{})
	if !tb.IsAllowedTool(name) && !cc.IsOperator {
		return nil, fmt.Errorf("tool %q is disabled under profile %q (set NEKTAR_TOOL_PROFILE=operator to enable)", name, tb.profile)
	}
	if len(rawArgs) == 0 {
		rawArgs = json.RawMessage(`{}`)
	}
	fn, ok := tb.toolHandlers()[name]
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", name)
	}
	return fn(ctx, rawArgs)
}
