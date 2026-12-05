package server

import (
	"context"
	"fmt"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/policy"
)

func registerMCPResourcesAndPrompts(srv *mcp.Server, tb *Toolbox) {
	registerMCPStaticResources(srv, tb)
	registerMCPMemoryResourceTemplates(srv, tb)
	registerMCPWorkflowPrompts(srv)
}

func registerMCPStaticResources(srv *mcp.Server, tb *Toolbox) {
	srv.AddResource(&mcp.Resource{
		URI:         "nektar://welcome",
		Name:        "Nektar Welcome Memory",
		Description: "Seeded starter memory fragments and usage instructions.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		res, err := tb.ExecRecall(ctx, memory.RecallInput{Memory: "welcome", Limit: 20})
		if err != nil {
			return nil, err
		}
		return jsonResourceResult(req.Params.URI, res), nil
	})

	srv.AddResource(&mcp.Resource{
		URI:         "nektar://memories",
		Name:        "Nektar Memories",
		Description: "List of all Git-compatible, BSV UTXO-anchored Memories with branch heads and anchor status.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		cc := CallerContextFor(ctx, policy.Principal{})
		repos, err := tb.mem.ListReposAuthorized(ctx, cc.Principal)
		if err != nil {
			return nil, err
		}
		return jsonResourceResult(req.Params.URI, map[string]any{"memories": repos, "repos": repos, "count": len(repos)}), nil
	})

	appResourceMeta := mcp.Meta{
		"ui": map[string]any{
			"prefersBorder": false,
			"csp": map[string]any{
				"connectDomains":  []string{},
				"resourceDomains": []string{},
			},
		},
	}

	for _, provURI := range []string{MCPAppProvenanceURI, MCPAppProvenanceLegacyURI} {
		srv.AddResource(&mcp.Resource{
			URI:         provURI,
			Name:        "Nektar Provenance Inspector (MCP App)",
			Description: "Interactive SEP-1865 MCP App displaying strict verified-word underlines, Dim AI phrasing, Mangle proof tree, PrivateMode ZK badge, visual fragment history SVG + word diff, 1-click supersede/contradict, and arXiv:2506.13246 cryptographic proofs.",
			MIMEType:    MCPAppMIMEType,
			Meta:        appResourceMeta,
		}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
			return &mcp.ReadResourceResult{
				Contents: []*mcp.ResourceContents{{
					URI:      req.Params.URI,
					MIMEType: MCPAppMIMEType,
					Text:     buildMCPAppProvenanceHTML(),
					Meta:     appResourceMeta,
				}},
			}, nil
		})
	}

	srv.AddResource(&mcp.Resource{
		URI:         MCPAppWalletSwitchboardURI,
		Name:        "Nektar Wallet Switchboard (MCP App)",
		Description: "Interactive SEP-1865 MCP App with 1-click Amber Testnet (:18430) <-> Emerald Mainnet (:18420) toggle, live sats & pre-split fuel UTXO pool, QR code, SpendGuard sliders, and 1-click Testnet faucet.",
		MIMEType:    MCPAppMIMEType,
		Meta:        appResourceMeta,
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: MCPAppMIMEType,
				Text:     buildMCPAppWalletSwitchboardHTML(tb.MintUIApprovalCapabilityToken()),
				Meta:     appResourceMeta,
			}},
		}, nil
	})

	srv.AddResource(&mcp.Resource{
		URI:         MCPAppMarketExplorerURI,
		Name:        "Nektar Market Explorer (MCP App)",
		Description: "Interactive SEP-1865 MCP App for Capsule & Pay-Per-Call WASM Box discovery, atomic multi-payee basis-point split preview, and 1-click Box test execution.",
		MIMEType:    MCPAppMIMEType,
		Meta:        appResourceMeta,
	}, func(_ context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: MCPAppMIMEType,
				Text:     buildMCPAppMarketExplorerHTML(),
				Meta:     appResourceMeta,
			}},
		}, nil
	})
}

func jsonResourceResult(uri string, payload any) *mcp.ReadResourceResult {
	return &mcp.ReadResourceResult{
		Contents: []*mcp.ResourceContents{{
			URI:      uri,
			MIMEType: "application/json",
			Text:     marshalPrettyJSON(payload),
		}},
	}
}

func registerMCPMemoryResourceTemplates(srv *mcp.Server, tb *Toolbox) {
	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "nektar://memory/{memory}/tree",
		Name:        "Memory File Tree",
		Description: "Active file tree snapshot of a Memory (default branch main).",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		memName := extractMemoryFromResourceURI(req.Params.URI, "/tree")
		if memName == "" {
			return nil, fmt.Errorf("invalid memory tree URI %q", req.Params.URI)
		}
		cc := CallerContextFor(ctx, policy.Principal{})
		c, tr, _, err := tb.mem.RepoTreeAuthorized(ctx, memName, memrepo.DefaultBranch, "", cc.Principal, cc.DisallowBorg)
		if err != nil {
			return nil, err
		}
		return jsonResourceResult(req.Params.URI, map[string]any{"memory": memName, "repo": memName, "commit": c, "tree": tr}), nil
	})

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "nektar://memory/{memory}/log",
		Name:        "Memory Commit Log",
		Description: "Recent signed Git/Metanet commits and BSV UTXO anchors for a Memory.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		memName := extractMemoryFromResourceURI(req.Params.URI, "/log")
		if memName == "" {
			return nil, fmt.Errorf("invalid memory log URI %q", req.Params.URI)
		}
		cc := CallerContextFor(ctx, policy.Principal{})
		commits, err := tb.mem.RepoLogAuthorized(ctx, memName, "", 50, cc.Principal)
		if err != nil {
			return nil, err
		}
		return jsonResourceResult(req.Params.URI, map[string]any{"memory": memName, "repo": memName, "commits": commits}), nil
	})

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "nektar://memory/{memory}/file/{+path}",
		Name:        "Memory File Content",
		Description: "Read a specific memory file at {path} inside Memory {memory}.",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		memName, relPath := extractMemoryFileFromResourceURI(req.Params.URI)
		if memName == "" || relPath == "" {
			return nil, fmt.Errorf("invalid memory file URI %q", req.Params.URI)
		}
		res, err := tb.ExecRepo(ctx, RepoToolInput{Action: "read", Memory: memName, Path: relPath})
		if err != nil {
			return nil, err
		}
		m, _ := res.(map[string]any)
		mime, _ := m["mediaType"].(string)
		if mime == "" {
			mime = "text/plain"
		}
		txt, _ := m["text"].(string)
		if txt == "" {
			txt = marshalPrettyJSON(res)
			mime = "application/json"
		}
		return &mcp.ReadResourceResult{
			Contents: []*mcp.ResourceContents{{
				URI:      req.Params.URI,
				MIMEType: mime,
				Text:     txt,
			}},
		}, nil
	})

	srv.AddResourceTemplate(&mcp.ResourceTemplate{
		URITemplate: "nektar://receipt/{token}",
		Name:        "Verified Receipt Provenance",
		Description: "Verify a nektarr1.* receipt token and return its cited source fragments, strict verified-word spans, and SPV status.",
		MIMEType:    "application/json",
	}, func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		tok := strings.TrimSpace(strings.TrimPrefix(req.Params.URI, "nektar://receipt/"))
		if tok == "" {
			return nil, fmt.Errorf("invalid receipt URI %q", req.Params.URI)
		}
		ver, err := tb.ExecVerifyReceipt(ctx, tok)
		if err != nil {
			return nil, err
		}
		return jsonResourceResult(req.Params.URI, ver), nil
	})
}

func registerMCPWorkflowPrompts(srv *mcp.Server) {
	srv.AddPrompt(&mcp.Prompt{
		Name:        "grounded_brief",
		Description: "Recall verified memory and draft a strictly grounded answer with a checkable nektarr1.* receipt footer.",
		Arguments: []*mcp.PromptArgument{
			{Name: "question", Description: "Factual question to answer from verified memory", Required: true},
			{Name: "memory", Description: "Optional Memory name to scope recall", Required: false},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		q := req.Params.Arguments["question"]
		memName := firstNonEmpty(req.Params.Arguments["memory"], req.Params.Arguments["repo"])
		scope := "across all readable memories"
		if memName != "" {
			scope = fmt.Sprintf("in memory %q", memName)
		}
		return &mcp.GetPromptResult{
			Description: "Recall and produce a strictly grounded, receipt-backed answer",
			Messages: []*mcp.PromptMessage{{
				Role: mcp.Role("user"),
				Content: &mcp.TextContent{
					Text: fmt.Sprintf("1. Call recall %s for query %q.\n2. Route every factual claim through groundedAnswer citing exact verified fragments.\n3. End with the exact receipt: and verify: footer returned by groundedAnswer (never fabricate a receipt; if nothing grounds, say so honestly).", scope, q),
				},
			}},
		}, nil
	})

	srv.AddPrompt(&mcp.Prompt{
		Name:        "fork_and_investigate",
		Description: "Create an isolated reasoning branch in a Memory, commit findings non-destructively, diff against main, and prepare a clean 3-way merge.",
		Arguments: []*mcp.PromptArgument{
			{Name: "memory", Description: "Target Memory name", Required: true},
			{Name: "branch", Description: "New branch name (e.g. working/research)", Required: true},
			{Name: "goal", Description: "Research or editing goal", Required: true},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		memName := firstNonEmpty(req.Params.Arguments["memory"], req.Params.Arguments["repo"])
		br := req.Params.Arguments["branch"]
		goal := req.Params.Arguments["goal"]
		return &mcp.GetPromptResult{
			Description: "Branch, commit findings, diff, and prepare a 3-way merge",
			Messages: []*mcp.PromptMessage{{
				Role: mcp.Role("user"),
				Content: &mcp.TextContent{
					Text: fmt.Sprintf("In Memory %q:\n1. Call memory {action:\"branch\", memory:%q, branch:%q} to create an isolated branch.\n2. Investigate %q and commit structured markdown notes via memory {action:\"commit\", memory:%q, branch:%q, path:\"notes/...\", text:..., message:...}.\n3. Call memory {action:\"diff\", memory:%q, from:\"main\", to:%q} to review exact line changes before proposing a 3-way merge.", memName, memName, br, goal, memName, br, memName, br),
				},
			}},
		}, nil
	})

	srv.AddPrompt(&mcp.Prompt{
		Name:        "audit_provenance",
		Description: "Audit line-by-line authorship (blame), strict NektarAnchor UTXO spend lineage, and selective disclosure proofs for a Memory.",
		Arguments: []*mcp.PromptArgument{
			{Name: "memory", Description: "Memory name to audit", Required: true},
			{Name: "path", Description: "Optional file path for line-by-line UTXO blame", Required: false},
		},
	}, func(_ context.Context, req *mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		memName := firstNonEmpty(req.Params.Arguments["memory"], req.Params.Arguments["repo"])
		p := req.Params.Arguments["path"]
		extra := ""
		if p != "" {
			extra = fmt.Sprintf("\n3. Call memory {action:\"blame\", memory:%q, path:%q} to trace every line to its authoring commit, modelId, and BSV UTXO.", memName, p)
		}
		return &mcp.GetPromptResult{
			Description: "Audit cryptographic provenance and UTXO lineage",
			Messages: []*mcp.PromptMessage{{
				Role: mcp.Role("user"),
				Content: &mcp.TextContent{
					Text: fmt.Sprintf("Audit Memory %q:\n1. Call memory {action:\"verify\", memory:%q} to verify strict NektarAnchor UTXO spend lineage (tx_{n-1}:0 -> tx_n:0), Merkle Automaton StateHash Q_n, MMR accumulator, and unified TagLeaf commitments.\n2. Call memory {action:\"log\", memory:%q} to review commit ancestry and any external Market Forks.%s", memName, memName, memName, extra),
				},
			}},
		}, nil
	})
}

func extractMemoryFromResourceURI(uri, suffix string) string {
	for _, prefix := range []string{"nektar://memory/", "nektar://repo/"} {
		if strings.HasPrefix(uri, prefix) && strings.HasSuffix(uri, suffix) {
			return strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(uri, prefix), suffix))
		}
	}
	return ""
}

func extractMemoryFileFromResourceURI(uri string) (string, string) {
	for _, prefix := range []string{"nektar://memory/", "nektar://repo/"} {
		if !strings.HasPrefix(uri, prefix) {
			continue
		}
		rest := strings.TrimPrefix(uri, prefix)
		idx := strings.Index(rest, "/file/")
		if idx <= 0 {
			return "", ""
		}
		return strings.TrimSpace(rest[:idx]), strings.TrimSpace(rest[idx+len("/file/"):])
	}
	return "", ""
}
