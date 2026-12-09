package server

import (
	"context"
	"encoding/json"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/buildinfo"
	"github.com/kryptokrates/nektar/internal/reasoning"
)

// NewMCPServerWithToolbox constructs the official modelcontextprotocol/go-sdk MCP server backed by the
// MECE Toolbox surface (`memory` = 5 provable-memory tools; `agent` = 10 MECE tools; `operator` = all 11/12 MECE tools),
// plus Git-native Memory Repo MCP Resource Templates, SEP-1865 MCP Apps, and Prompts.
func NewMCPServerWithToolbox(tb *Toolbox) *mcp.Server {
	caps := &mcp.ServerCapabilities{}
	caps.AddExtension("io.modelcontextprotocol/ui", map[string]any{
		"mimeTypes": []string{MCPAppMIMEType},
	})
	instructions := "Nektar Provable Agent Memory: (1) Factual grounding: call `recall` first, route factual claims through `groundedAnswer`, and preserve the `receipt: nektarr1.*` + `verify:` footer verbatim (proofs show recorded + unaltered + derivable, never objective truth). On CLI / non-SEP-1865 hosts (Claude Code, Codex, Gemini CLI, OpenCode, Hermes), render `refLinkedAnswer` (or `linkedAnswer`) verbatim so verified phrases appear as underlined clickable links; never link unverified phrasing. (2) Write/manage Memories: `remember` for 1-call notes/files, `memory` for Git version control, bulk ingest, watch, anchor, forget, and .nkt capsule import/export. (3) Verify or prove receipts via `verify`."
	if tb.Profile() != "memory" {
		instructions = "Nektar v0.1 MECE Toolset (5-Word Vocabulary: Memory, Capsule, Box, Hub, Receipt): (1) Factual grounding: call `recall` first, route factual claims through `groundedAnswer`, and preserve the `receipt: nektarr1.*` + `verify:` footer verbatim (proofs show recorded + unaltered + derivable, never objective truth). On CLI / non-SEP-1865 hosts, render `refLinkedAnswer` (or `linkedAnswer`) verbatim so verified phrases appear as underlined clickable links; never link unverified phrasing. (2) Write/manage Memories: `remember` for 1-call notes/files, `memory` for version control, bulk ingest, watch, anchor, forget, and .nkt import/export. (3) Verify or prove anything via `verify` (`nektarr1.*`, `nektarx1.*`, SPV/MMR/ZK). (4) Trade Capsules via `market`, run/publish/pipeline WASM Boxes via `box`, manage Hubs/handles via `network`, and inspect wallet/health via `node`."
	}
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "nektar",
		Version: buildinfo.CleanVersion(),
	}, &mcp.ServerOptions{
		Capabilities: caps,
		Instructions: instructions,
	})

	registerMCPResourcesAndPrompts(srv, tb)
	registerMCPMemoryTools(srv, tb)
	if tb.Profile() != "memory" {
		registerMCPExtendedAgentTools(srv, tb)
	}
	if tb.Profile() != "agent" && tb.Profile() != "memory" {
		registerMCPOperatorTools(srv, tb)
	}
	_ = reasoning.TruthNote
	return srv
}

func registerMCPMemoryTools(srv *mcp.Server, tb *Toolbox) {
	groundedAppMeta := mcp.Meta{
		"ui": map[string]any{
			"resourceUri": MCPAppGroundedAnswerURI,
			"visibility":  []string{"model", "app"},
		},
	}

	// --- 5 Core Provable Memory Tools (`memory` default profile) ---
	addMCPToolWithMeta(srv, tb, "recall",
		"Search Memories using 3-way hybrid recall (BM25 + HNSW vectors + graph), time-travel (`atCommit`), or inspect a fragment's Knowledge DAG (`lineageSeq`). Omit `memory` to search across all readable Memories.",
		groundedAppMeta,
		func(ctx context.Context, in MCPRecallInput) (any, error) { return tb.ExecRecallMECE(ctx, in) })

	addMCPTool(srv, tb, "remember",
		"Save, update, supersede, or contradict a single provenance-signed fact or file in a Memory (private-by-default unless `public:true`).",
		func(ctx context.Context, in MCPRememberInput) (any, error) { return tb.ExecRememberMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "groundedAnswer",
		"Verify claims against recalled memory fragments (quote + Google Mangle Datalog), strip hallucinations, and issue a signed `nektarr1.*` Memory Receipt. On CLI / non-SEP-1865 hosts, output `refLinkedAnswer` (reference-style clickable links) or `linkedAnswer` verbatim plus the `receipt:` / `verify:` footer.",
		groundedAppMeta,
		func(ctx context.Context, in MCPGroundedAnswerInput) (any, error) { return tb.ExecGroundedAnswerMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "verify",
		"Verify any Memory Receipt (`nektarr1.*`) or Box Receipt (`nektarx1.*`), or generate SPV / MMR / selective-disclosure / BN254 PLONK ZK proofs (`action: receipt|spv|compact|consistency|fields|zk`).",
		groundedAppMeta,
		func(ctx context.Context, in MCPVerifyInput) (any, error) { return tb.ExecVerifyMECE(ctx, in) })

	addMCPTool(srv, tb, "memory",
		"Manage Git-versioned Memories, bulk ingestion, repo watching, anchoring, shredding, and .nkt Capsule export/import (`action: list|read|tree|log|show|diff|blame|branch|fork|merge|revert|cherryPick|tag|bisect|rm|forget|anchor|export|import|ingest|watch|unwatch|pinSymbol`).",
		func(ctx context.Context, in MCPMemoryInput) (any, error) { return tb.ExecMemoryMECE(ctx, in) })
}

func registerMCPExtendedAgentTools(srv *mcp.Server, tb *Toolbox) {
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

	// --- 5 Extended Market / Box / Network / Node Tools (`agent` & `operator` profiles) ---

	addMCPTool(srv, tb, "ontology",
		"Manage domain TBox ontologies (`ont-*`), Bridge Shards, JevGraph extraction, edge review, and axioms (`action: init|list|show|validate|extract|edges|review|align|commitAxioms`).",
		func(ctx context.Context, in MCPOntologyInput) (any, error) { return tb.ExecOntologyMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "market",
		"Search Hubs, buy or sell scrubbed Capsules, manage 0%-CPU Standing Orders, inspect deals, and read the NMU-1 ticker (`action: search|buy|sell|orders|orderCreate|orderSteer|orderCancel|deals|ticker|subscriptions|revokeSubscription`).",
		marketAppMeta,
		func(ctx context.Context, in MCPMarketInput) (any, error) { return tb.ExecMarketMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "box",
		"List, call (auto-routing local sandbox vs remote HTTP 402 / SEV-SNP), publish, or chain Memory->Box pipelines (`action: list|call|publish|pipeline`) returning signed `nektarx1.*` Box Receipts.",
		marketAppMeta,
		func(ctx context.Context, in MCPBoxInput) (any, error) { return tb.ExecBoxMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "network",
		"Discover peers & BRC-180 Hubs, join/leave Hubs, or claim/show/resolve `<handle>@nektar.run` identities (`action: peers|joinHub|leaveHub|handleClaim|handleShow|handleResolve`).",
		marketAppMeta,
		func(ctx context.Context, in MCPNetworkInput) (any, error) { return tb.ExecNetworkMECE(ctx, in) })

	addMCPToolWithMeta(srv, tb, "node",
		"Inspect active network profile, wallet balance, SpendGuard limits, funding/faucet, pending approvals, or run node health diagnostics (`action: status|fund|doctor|approvals`).",
		walletAppMeta,
		func(ctx context.Context, in MCPNodeInput) (any, error) { return tb.ExecNodeMECE(ctx, in) })
}

func registerMCPOperatorTools(srv *mcp.Server, tb *Toolbox) {
	// --- 1 MECE Operator-Only Tool ---
	addMCPTool(srv, tb, "security",
		"Manage BRC-369 Borg encryption groups, CLKA clearances, lattice epoch rotation, and Cedar policy dry-run authorization (`action: borg|clearance|rotateLattice|authorize`).",
		func(ctx context.Context, in MCPSecurityInput) (any, error) { return tb.ExecSecurityMECE(ctx, in) })
}

func addMCPTool[In any](srv *mcp.Server, tb *Toolbox, name, desc string, fn func(context.Context, In) (any, error)) {
	addMCPToolWithMeta(srv, tb, name, desc, nil, fn)
}

func clientSupportsMCPApps(ctx context.Context, req *mcp.CallToolRequest) bool {
	if meta, ok := mcpClientMetaFrom(ctx); ok && meta.MCPApps {
		return true
	}
	if req == nil || req.Session == nil {
		return false
	}
	initParams := req.Session.InitializeParams()
	if initParams == nil || initParams.Capabilities == nil {
		return false
	}
	if _, ok := initParams.Capabilities.Extensions["io.modelcontextprotocol/ui"]; ok {
		return true
	}
	if _, ok := initParams.Capabilities.Experimental["io.modelcontextprotocol/ui"]; ok {
		return true
	}
	return false
}

func recordMCPToolClientActivity(ctx context.Context, tb *Toolbox, req *mcp.CallToolRequest, toolName string) context.Context {
	var cName, cVer string
	if req != nil && req.Session != nil {
		if initParams := req.Session.InitializeParams(); initParams != nil && initParams.ClientInfo != nil {
			cName = initParams.ClientInfo.Name
			cVer = initParams.ClientInfo.Version
		}
	}
	if cName == "" {
		if meta, ok := mcpClientMetaFrom(ctx); ok && meta.Name != "" {
			cName = meta.Name
			cVer = meta.Version
		}
	}
	if cName == "" {
		cName = CallerLabelFromContext(ctx)
	}
	if cName != "" {
		if tb != nil && tb.activity != nil {
			tb.activity.Record(cName, cVer, toolName)
		}
		if CallerLabelFromContext(ctx) == "" {
			ctx = WithCallerLabel(ctx, cName)
		}
	}
	return ctx
}

func attachMCPDisplayMeta(ctx context.Context, req *mcp.CallToolRequest, name string, res any) any {
	if name != "groundedAnswer" || res == nil {
		return res
	}
	b, err := json.Marshal(res)
	if err != nil {
		return res
	}
	var m map[string]any
	if uErr := json.Unmarshal(b, &m); uErr != nil || m == nil {
		return res
	}
	if clientSupportsMCPApps(ctx, req) {
		m["renderMode"] = "mcp-app"
		return m
	}
	m["renderMode"] = "cli-markdown"
	m["displayHint"] = "This MCP host does not advertise SEP-1865 MCP Apps. Output `refLinkedAnswer` (or `linkedAnswer`) verbatim so verified phrases render as underlined clickable terminal links, followed by `footer` outside code fences. Never hyperlink unverified phrasing."
	return m
}

func addMCPToolWithMeta[In any](srv *mcp.Server, tb *Toolbox, name, desc string, meta mcp.Meta, fn func(context.Context, In) (any, error)) {
	mcp.AddTool(srv, &mcp.Tool{
		Name:        name,
		Description: desc,
		Meta:        meta,
	}, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx = recordMCPToolClientActivity(ctx, tb, req, name)
		res, err := fn(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return jsonToolResult(attachMCPDisplayMeta(ctx, req, name, res))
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
