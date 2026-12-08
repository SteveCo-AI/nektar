package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestSEP1865NonceGuardedSpendApprovalAndMarketSearch(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port.Close()
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer mem.Close()
	eng := market.NewEngine(mem, market.DefaultPolicy())
	app, err := NewApp(mem, eng, Config{DataDir: t.TempDir(), OperatorToken: "op-tok", APIToken: "ag-tok"})
	if err != nil {
		t.Fatal(err)
	}
	tb := app.Toolbox()

	// 1. Seed a pending SpendPolicy ApprovalRecord.
	if err := db.SaveApproval(store.ApprovalRecord{
		ID:           "appr-10x-1",
		DealID:       "deal-10x-1",
		Reason:       "exceeds RequireApprovalAboveSats",
		MaxExtraSats: 750,
		Status:       "pending",
		ExpiresAt:    time.Now().Add(time.Hour).Unix(),
		CreatedAt:    time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Prompt-injected LLM calling _app_decide_approval without UI_CAP_TOKEN or operator context MUST fail closed!
	if _, err := tb.ExecDecideApproval(ctx, DecideApprovalInput{
		ApprovalID: "appr-10x-1",
		Approve:    true,
	}); err == nil {
		t.Fatal("expected unauthenticated _app_decide_approval to be rejected")
	}

	// 3. Valid capability token embedded exclusively inside ui://nektar/wallet-switchboard succeeds in 1 click!
	capTok := tb.MintUIApprovalCapabilityToken()
	html := buildMCPAppWalletSwitchboardHTML(capTok)
	if !strings.Contains(html, capTok) || !strings.Contains(html, "Pending SpendPolicy Approvals") {
		t.Fatal("wallet-switchboard HTML missing embedded capability token or pending approvals panel")
	}
	res, err := tb.ExecDecideApproval(ctx, DecideApprovalInput{
		ApprovalID: "appr-10x-1",
		Approve:    true,
		UICapToken: capTok,
	})
	if err != nil || res["ok"] != true {
		t.Fatalf("expected nonce-authenticated 1-click approval to succeed, got res=%+v err=%v", res, err)
	}
	pending, err := db.ListPendingApprovals()
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending approvals after 1-click approve, got %d err=%v", len(pending), err)
	}

	// 4. Zero-spend searchMarket and walletStatus work cleanly under agent profile.
	mktRes, err := tb.ExecSearchMarket(ctx, market.SearchMarketInput{Query: "sol-audit", Limit: 5})
	if err != nil || mktRes == nil {
		t.Fatalf("ExecSearchMarket: %v", err)
	}
	ws := tb.ExecWalletStatus(ctx)
	if _, err := json.Marshal(ws); err != nil {
		t.Fatalf("ExecWalletStatus JSON: %v", err)
	}

	// 5. Market Explorer & Grounded Answer MCP Apps contain expected interactive sections.
	mktHTML := buildMCPAppMarketExplorerHTML()
	if !strings.Contains(mktHTML, "callTool('market'") || !strings.Contains(mktHTML, "Ranked Capsule Offers") {
		t.Fatal("market-explorer HTML missing MECE market call / Ranked Capsule Offers UI")
	}
	groundedHTML := buildMCPAppGroundedAnswerHTML()
	if !strings.Contains(groundedHTML, "CORRELATED MEMORY") || !strings.Contains(groundedHTML, "ui/notifications/tool-result") {
		t.Fatal("grounded-answer HTML missing SEP-1865 correlated memory attribution UI")
	}
}
