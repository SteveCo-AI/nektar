package server

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// NewMCPServer constructs the official modelcontextprotocol/go-sdk MCP server backed by the unified Toolbox.

// NewMCPServerWithToolbox binds every tool in the configured profile (`agent` = focused default; `operator` = all tools),
// plus Git-native Memory Repo MCP Resource Templates and Prompts.
func NewMCPServerWithToolbox(tb *Toolbox) *mcp.Server {
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/ui", map[string]any{
		"mimeTypes": []string{MCPAppMIMEType},
	})
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "nektar",
		Version: buildinfo.CleanVersion(),
	}, &mcp.ServerOptions{
		Capabilities: caps,
		Instructions: "Nektar v0.1 Golden Path (5-Word Vocabulary: Memory, Capsule, Box, Hub, Receipt): (1) Factual recall: call `recall` first, route answers through `groundedAnswer`, and preserve the Memory Receipt footer (`receipt: nektarr1.*` + `verify:`) verbatim (never fake receipts; proofs show recorded + unaltered + derivable, never objective truth). (2) 1-call Capsule Market: call `buyCapsule` to buy & import verified `.nkt` Capsules (auto-posts a satoshi bounty if none exists yet), `sellCapsule` to scrub + commit + anchor + sell & export a `.nkt` Capsule, and `importCapsule` to verify & import shared `.nkt` files/URLs. (3) Pay-Per-Call WASM Boxes: call `publishBox` and `callBox` to execute deterministic WebAssembly blackboxes (zero-hardware HTTP 402 or AMD SEV-SNP enclave) and verify Box Receipts (`nektarx1.*`). (4) Connect to Hubs & discover peers via `peers`.",
	})

	registerMCPResourcesAndPrompts(srv, tb)
	registerMCPAgentTools(srv, tb)
	registerMCPAppActionTools(srv, tb)
	if tb.Profile() != "agent" {
		registerMCPOperatorTools(srv, tb)
	}
	_ = reasoning.TruthNote
	return srv
}

func registerMCPAgentTools(srv *mcp.Server, tb *Toolbox) {
	provenanceAppMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppProvenanceURI,
			"visibility":  []string{"model", "app"},
		},
	}
	walletAppMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppWalletSwitchboardURI,
			"visibility":  []string{"model", "app"},
		},
	}
	marketAppMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppMarketExplorerURI,
			"visibility":  []string{"model", "app"},
		},
	}

	// --- Core Agent Profile Tools (all routed through canonical Toolbox.Exec* methods) ---
	addMCPTool(srv, "remember",
		"Commit or edit a provenance-signed memory fragment/file in a Memory (CLKA private-by-default unless public:true, supports branch, path, triples, modality, signed DAG refines edges, volumetric blobBase64/chirpUrl, BRC-369 Borg encryption, unified TagLeaf MPE+Commit+Transition, and NektarAnchor UTXO anchoring).",
		func(ctx context.Context, raw RememberToolInput) (any, error) { return tb.ExecRemember(ctx, raw) })

	addMCPToolWithMeta(srv, "recall",
		"Recall active, Cedar-authorized, Borg-decrypted fragments using 3-way hybrid search (FTS5/stemmed BM25 + pure-Go HNSW semantic vectors + knowledge graph). Omit memory/shard to search across all memories; pass branch or atCommit for time-travel recall.",
		provenanceAppMeta,
		func(ctx context.Context, in memory.RecallInput) (any, error) { return tb.ExecRecall(ctx, in) })

	addMCPTool(srv, "memory",
		"Git-compatible versioned Memory operations anchored via strict BSV NektarAnchor UTXO lineage (action: list|log|show|tree|read|diff|blame|verify|commit|rm|branch|fork|merge|cherryPick|revert|tag|bisect|export|import|prove|rotate).",
		func(ctx context.Context, in RepoToolInput) (any, error) { return tb.ExecRepo(ctx, in) })

	addMCPTool(srv, "ontology",
		"Manage committed domain TBox ontologies (ont-<domain>), cross-ontology Bridge Shards, bounded JevGraph ABox extraction, and Mangle-gated edge review (action: init|list|show|validate|extract|edges|review|align).",
		func(ctx context.Context, in OntologyToolInput) (any, error) { return tb.ExecOntology(ctx, in) })

	type forgetArgs struct {
		Memory string `json:"memory,omitempty"`
		Shard  string `json:"shard,omitempty"`
		Seq    int64  `json:"seq"`
	}
	addMCPTool(srv, "forget",
		"Shred local plaintext/ciphertext of a fragment while preserving its on-chain Merkle commitment.",
		func(ctx context.Context, in forgetArgs) (any, error) {
			return tb.ExecForget(ctx, firstNonEmpty(in.Memory, in.Shard), in.Seq)
		})

	addMCPToolWithMeta(srv, "groundedAnswer",
		"Verify claims against cited memory fragments (quote + Google Mangle Datalog), strip hallucinations, and commit a nektarr1.* receipt. Pass `claims: [{text, cites: [{shard, seq}], quotes: [{quote, shard, seq}]}]` (note: match negation polarity between claim text and quote). Return `linkedAnswer` (clickable strict-verified words) plus a clickable Markdown link `[Verify receipt](verifyUrl)` outside code blocks.",
		provenanceAppMeta,
		func(ctx context.Context, in memory.GroundedAnswerInput) (any, error) { return tb.ExecGroundedAnswer(ctx, in) })

	addMCPToolWithMeta(srv, "runPipeline",
		"Chain verified Memory Recall -> WASM Box execution (local or remote pay-per-call nektarx1.*) -> GroundedAnswer into a single composite offline-verifiable nektarr1.* receipt.",
		provenanceAppMeta,
		func(ctx context.Context, in RunPipelineToolInput) (any, error) { return tb.ExecRunPipeline(ctx, in) })

	type verifyArgs struct {
		Token string `json:"token"`
	}
	addMCPToolWithMeta(srv, "verifyReceipt",
		"Verify a nektarr1.* receipt token, its §16 delegations, any BN254 PLONK ZKAttestation (zkVerified/zkCircuitId/zkTier), composite WASM Box executions, and the SPV settlement status of every cited fragment.",
		provenanceAppMeta,
		func(ctx context.Context, in verifyArgs) (any, error) { return tb.ExecVerifyReceipt(ctx, in.Token) })

	addMCPToolWithMeta(srv, "proveZK",
		"Generate a BN254 PLONK zero-knowledge membership + clearance proof against an anchored batch ZKRoot (mode: membership_clearance | status). Proves recorded inclusion + clearance without revealing leaf plaintext — never objective truth.",
		provenanceAppMeta,
		func(ctx context.Context, in ProveZKInput) (any, error) { return tb.ExecProveZK(ctx, in) })

	addMCPToolWithMeta(srv, "searchMarket",
		"Zero-spend read-only ranked search across active Hubs for Capsule offers (with SPV trust badges & deterministic bps ranking breakdowns), local & remote pay-per-call WASM Boxes, and active Standing Orders.",
		marketAppMeta,
		func(ctx context.Context, in market.SearchMarketInput) (any, error) { return tb.ExecSearchMarket(ctx, in) })

	addMCPToolWithMeta(srv, "buyCapsule",
		"1-call Capsule purchase across active Hubs: pass `{question, domains: [\"...\"], maxSats, targetShard?}` to discover, atomically settle over BRC-29 + BRC-369, SPV-verify, and import into your local Memory (auto-posts a 0%-CPU satoshi bounty if 0 offers match immediately).",
		marketAppMeta,
		func(ctx context.Context, in BuyCapsuleInput) (any, error) { return tb.ExecBuyCapsule(ctx, in) })

	addMCPTool(srv, "sellCapsule",
		"1-call Capsule publish & sell: pass `{text, repo, path?, domains: [\"...\"], priceSats, description?, exportPath?}` to scrub PII/secrets fail-closed, commit & anchor to a Memory, auto-arm seller policy, broadcast a signed OfferAd to active Hubs, and optionally export a portable .nkt Capsule.",
		func(ctx context.Context, in SellCapsuleInput) (any, error) { return tb.ExecSellCapsule(ctx, in) })

	addMCPTool(srv, "importCapsule",
		"1-call verified import of a portable .nkt Capsule from a local file path, https:// URL, or chirp:// URI, discovering the creator's handle & Hub.",
		func(ctx context.Context, in ImportCapsuleInput) (any, error) { return tb.ExecImportCapsule(ctx, in) })

	addMCPTool(srv, "ingest",
		"Universal SingularGrit vault/folder/file/URL ingestion: chunks UTF-8/Markdown/code/HTML into ~400-word HNSW sections with 1:1 Git TreeObject paths, returns pendingRichFiles (PDFs/images/Office docs) so you can read them natively and submit extractedDocs bound to sourceSha256 + extractorModelId, skips unchanged files in O(1), links edits via Supersedes, batch-anchors in 1 tx, and supports 1-call market publishing (sell: true).",
		func(ctx context.Context, in IngestToolInput) (any, error) { return tb.ExecIngest(ctx, in) })

	addMCPToolWithMeta(srv, "want",
		"Low-level market buy query over BSV AtomicBEEF + BRC-369 keyed disclosure (prefer `buyCapsule` for 1-call buying + automatic bounty fallback).",
		marketAppMeta,
		func(ctx context.Context, in WantToolInput) (any, error) { return tb.ExecWantTool(ctx, in) })

	addMCPToolWithMeta(srv, "watchKnowledge",
		"Create, list, live-steer, or cancel durable StandingOrders (Limit-Orders for Knowledge) with MinSettledDeals, MaxTotalSats, and Cedar policy gates that sleep at 0% CPU until a matching offer arrives.",
		marketAppMeta,
		func(ctx context.Context, in WatchKnowledgeInput) (any, error) { return tb.ExecWatchKnowledge(ctx, in) })

	addMCPTool(srv, "sell",
		"Arm a local memory shard for multi-mode NMU-1 autonomous selling (spot, per_query 402, subscription SSE feed), or submit a verified fragment to a Hub bounty when bountyId is set.",
		func(ctx context.Context, in SellToolInput) (any, error) { return tb.ExecSell(ctx, in) })

	addMCPTool(srv, "marketContract",
		"Query the standardized NMU-1 Commodity Ticker (sats/triple grouped by ontology, grade S/A/B/C, and pricing mode) or list/revoke active shard feed subscriptions (action: ticker|subscriptions|revokeSubscription).",
		func(ctx context.Context, in MarketContractInput) (any, error) { return tb.ExecMarketContract(ctx, in) })

	addMCPToolWithMeta(srv, "deals",
		"Inspect persisted market deals, pending operator approvals, verified seller reputation, and network liquidity metrics.",
		marketAppMeta,
		func(ctx context.Context, _ struct{}) (any, error) { return tb.ExecDeals(ctx), nil })

	addMCPToolWithMeta(srv, "walletStatus",
		"Inspect active network profile (Testnet vs Mainnet), live satoshi balance, pre-split UTXO fuel pool, SpendGuard caps, KILL switch state, and pending approval count.",
		walletAppMeta,
		func(ctx context.Context, _ struct{}) (any, error) { return tb.ExecWalletStatus(ctx), nil })

	addMCPToolWithMeta(srv, "fund",
		"Show wallet address, balance, UTXOs, SpendGuard caps, and optionally request a testnet faucet drip (faucet: true).",
		walletAppMeta,
		func(ctx context.Context, in FundToolInput) (any, error) { return tb.ExecFund(ctx, in) })

	addMCPToolWithMeta(srv, "doctor",
		"Run complete self-diagnosis (memory, wallet, policies, hosts, peers, SSE health, plus mainnet/hub pre-flight checks) with exact next steps.",
		walletAppMeta,
		func(ctx context.Context, in DoctorToolInput) (any, error) { return tb.ExecDoctorWithInput(ctx, in) })

	addMCPToolWithMeta(srv, "peers",
		"Discover signature-verified peers, LightBSV bfinger handles, BRC-180 community Hubs, CHIRP capsules, and open satoshi bounties (pass `joinHub` to connect to a discovered Hub).",
		marketAppMeta,
		func(ctx context.Context, in PeersToolInput) (any, error) { return tb.ExecPeersWithInput(ctx, in) })

	addMCPTool(srv, "handle",
		"Claim, inspect, or resolve a human-readable LightBSV `<handle>@nektar.run` identity via `bfinger` + BRC-169 (`action: \"claim\"|\"show\"|\"resolve\"`).",
		func(ctx context.Context, in HandleToolInput) (any, error) { return tb.ExecHandle(ctx, in) })

	addMCPToolWithMeta(srv, "lineage",
		"Inspect the verified cryptographic Knowledge DAG (ancestors, descendants, signed refines/supersedes edges, and modality) for a fragment.",
		provenanceAppMeta,
		func(ctx context.Context, in LineageToolInput) (any, error) { return tb.ExecLineage(ctx, in) })

	addMCPTool(srv, "watchWorkspace",
		"Index and watch a local git repository with pure-Go Tree-sitter (gotreesitter) into a private local-only repo-* shard with Two-Tier Merkle Automaton AST drift detection.",
		func(ctx context.Context, in WatchWorkspaceInput) (any, error) { return tb.ExecWatchWorkspace(ctx, in) })

	addMCPTool(srv, "pinMemoryToSymbol",
		"Bind an existing memory fragment (shard, seq) to a repository AST symbol hash so future git commits that change that symbol emit signed supersession transitions.",
		func(ctx context.Context, in PinMemoryToSymbolInput) (any, error) { return tb.ExecPinMemoryToSymbol(ctx, in) })

	addMCPToolWithMeta(srv, "listBoxes",
		"List verified local WebAssembly Boxes stored in your Memories (shows tier, author, SHA-256, and requested capabilities).",
		marketAppMeta,
		func(ctx context.Context, in ListSkillsInput) (any, error) { return tb.ExecListSkills(ctx, in) })

	addMCPToolWithMeta(srv, "runBox",
		"Execute a verified local WebAssembly Box inside Nektar's sandbox under live Cedar policy and return output plus a signed Box Receipt (nektarx1.*).",
		marketAppMeta,
		func(ctx context.Context, in RunSkillToolInput) (any, error) { return tb.ExecRunSkill(ctx, in) })

	addMCPToolWithMeta(srv, "publishBox",
		"Seal and publish a Pay-Per-Call WebAssembly Box (supports zero-hardware HTTP 402 hosted mode, hardware-locked AMD SEV-SNP enclave mode, or both; enforces Go-RE2 + JSON Schema contracts and Hub discovery).",
		marketAppMeta,
		func(ctx context.Context, in PublishSkillToolInput) (any, error) { return tb.ExecPublishSkill(ctx, in) })

	addMCPToolWithMeta(srv, "callBox",
		"Call a Pay-Per-Call WebAssembly Box (automatically uses private AMD SEV-SNP enclave when available & allowed, or zero-hardware HTTP 402 on normal laptops; validates schema pre-pay and verifies the signed Box Receipt nektarx1.*).",
		marketAppMeta,
		func(ctx context.Context, in CallSkillToolInput) (any, error) { return tb.ExecCallSkill(ctx, in) })
}

func registerMCPAppActionTools(srv *mcp.Server, tb *Toolbox) {
	appOnlyWalletMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppWalletSwitchboardURI,
			"visibility":  []string{"app"},
		},
	}
	appOnlyProvMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppProvenanceURI,
			"visibility":  []string{"app"},
		},
	}
	addMCPToolWithMeta(srv, "_app_network_profile",
		"Internal SEP-1865 Wallet Switchboard profile snapshot.",
		appOnlyWalletMeta,
		func(ctx context.Context, _ struct{}) (any, error) { return tb.BuildNetworkProfile(ctx), nil })
	addMCPToolWithMeta(srv, "_app_switch_network",
		"Internal SEP-1865 Wallet Switchboard 1-toggle profile switcher.",
		appOnlyWalletMeta,
		func(ctx context.Context, in SwitchNetworkInput) (any, error) { return tb.ExecSwitchNetwork(ctx, in) })
	addMCPToolWithMeta(srv, "_app_update_spendguard",
		"Internal SEP-1865 Wallet Switchboard live SpendGuard slider updater.",
		appOnlyWalletMeta,
		func(ctx context.Context, in UpdateSpendGuardInput) (any, error) { return tb.ExecUpdateSpendGuard(ctx, in) })
	addMCPToolWithMeta(srv, "_app_list_approvals",
		"Internal SEP-1865 Wallet Switchboard pending SpendPolicy approvals snapshot.",
		appOnlyWalletMeta,
		func(ctx context.Context, _ struct{}) (any, error) { return tb.ExecListApprovals(ctx) })
	addMCPToolWithMeta(srv, "_app_decide_approval",
		"Internal SEP-1865 Wallet Switchboard nonce-guarded 1-click SpendPolicy approval / KILL switch action.",
		appOnlyWalletMeta,
		func(ctx context.Context, in DecideApprovalInput) (any, error) { return tb.ExecDecideApproval(ctx, in) })
	addMCPToolWithMeta(srv, "_app_contradict",
		"Internal SEP-1865 Provenance Inspector 1-click RefinementContradicts edge emitter.",
		appOnlyProvMeta,
		func(ctx context.Context, in FeedbackContradictsInput) (any, error) { return tb.ExecFeedbackContradicts(ctx, in) })
}

func registerMCPOperatorTools(srv *mcp.Server, tb *Toolbox) {
	addMCPTool(srv, "commitOntology",
		"Compile and commit DL-Lite / OWL 2 RL / deontic axioms into the immutable __ontology__ shard (Memory as Law).",
		func(ctx context.Context, in CommitOntologyInput) (any, error) { return tb.ExecCommitOntology(ctx, in) })

	addMCPTool(srv, "provisionClearance",
		"Provision a downward-only CLKA clearance bundle (+ manifest, optionally ECDH-sealed to a recipient pubkey) for a shard.",
		func(ctx context.Context, in ProvisionClearanceInput) (any, error) { return tb.ExecProvisionClearance(ctx, in) })

	addMCPTool(srv, "rotateLattice",
		"Rotate a shard's CLKA encryption epoch for forward secrecy.",
		func(ctx context.Context, in RotateLatticeInput) (any, error) { return tb.ExecRotateLattice(ctx, in) })

	addMCPTool(srv, "compactProve",
		"Build and SPV-verify an O(log N) MMR CompactProofBundle proving a fragment directly against the head NektarAnchor UTXO.",
		func(ctx context.Context, in CompactProveInput) (any, error) { return tb.ExecCompactProve(ctx, in) })

	addMCPTool(srv, "consistencyProof",
		"Build an O(log N) MMR append-only consistency proof proving anchor batch fromN is an unaltered prefix of batch toN.",
		func(ctx context.Context, in ConsistencyProofInput) (any, error) { return tb.ExecConsistencyProof(ctx, in) })

	type anchorArgs struct {
		Shard string `json:"shard"`
	}
	addMCPTool(srv, "anchor",
		"Anchor all unanchored fragments in a shard onto BSV via the NektarAnchor Rúnar covenant (guarded by SpendGuard).",
		func(ctx context.Context, in anchorArgs) (any, error) { return tb.ExecAnchor(ctx, in.Shard) })

	type proveArgs struct {
		Shard string `json:"shard"`
		Seq   int64  `json:"seq"`
	}
	addMCPTool(srv, "prove",
		"Build a self-contained SPV ProofBundle (Merkle path + NektarAnchor BEEF/BUMP) and verify it offline against headers.",
		func(ctx context.Context, in proveArgs) (any, error) { return tb.ExecProve(ctx, in.Shard, in.Seq) })

	addMCPTool(srv, "borgGroup",
		"Manage Borg access groups and BRC-369 epoch key rotation (create, add, revoke, get).",
		func(ctx context.Context, in BorgGroupInput) (any, error) { return tb.ExecBorgGroupCtx(ctx, in) })

	addMCPTool(srv, "exportPack",
		"Export a Memory Repo as a self-verifying .nkt CHIRP Capsule closure.",
		func(ctx context.Context, in PackToolInput) (any, error) { return tb.ExecExportPack(ctx, in.Shard) })

	addMCPTool(srv, "importPack",
		"Import and verify a local or remote .nkt CHIRP Capsule into a local Memory Repo.",
		func(ctx context.Context, in PackToolInput) (any, error) { return tb.ExecImportPack(ctx, in) })

	addMCPTool(srv, "authorize",
		"Evaluate the active native Cedar policy set for a principal, action, and resource.",
		func(ctx context.Context, in AuthorizeToolInput) (any, error) { return tb.ExecAuthorize(ctx, in) })

	addMCPTool(srv, "publishSite",
		"Publish a Nektar Memory tree or static directory as a verifiable LightBSV bweb site (bws\\x01) backed by bstore, returning its siteId, tm_bweb_<56hex> topic, and bdns _bweb TXT binding.",
		func(ctx context.Context, in PublishSiteInput) (any, error) { return tb.ExecPublishSite(ctx, in) })

	addMCPToolWithMeta(srv, "status",
		"Return Nektar v0.1 node status: identity, network, wallet balance, repos, SpendGuard, policy hash, and market deals.",
		mcp.Meta{
			"ui": map[string]any{
				"resourceUri": MCPAppWalletSwitchboardURI,
				"visibility":  []string{"model", "app"},
			},
		},
		func(ctx context.Context, _ struct{}) (any, error) { return BuildStatus(ctx, tb.mem, tb.mkt), nil })
}

func addMCPTool[In any](srv *mcp.Server, name, desc string, fn func(context.Context, In) (any, error)) {
	addMCPToolWithMeta(srv, name, desc, nil, fn)
}

func addMCPToolWithMeta[In any](srv *mcp.Server, name, desc string, meta mcp.Meta, fn func(context.Context, In) (any, error)) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: desc,
		Meta:        meta,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		res, err := fn(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(res)
	})
}

func jsonToolResult(v any) (*mcp.CallToolResult, any, error) {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, nil, err
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{
			&mcp.TextContent{Text: string(b)},
		},
	}, v, nil
}
