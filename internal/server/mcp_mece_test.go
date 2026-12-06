package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func newMECETestToolbox(t *testing.T, profile string) *Toolbox {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	return NewToolbox(mem, mkt, nil, nil, nil, profile)
}

func TestMCPMECESurfaceAndTokenBudget(t *testing.T) {
	ctx := context.Background()

	// 1. Agent profile MUST expose exactly 10 MECE tools, zero _app_* leakage, and compact schema JSON.
	tbAgent := newMECETestToolbox(t, "agent")
	srvAgent := NewMCPServerWithToolbox(tbAgent)
	t1, t2 := mcp.NewInMemoryTransports()
	if _, err := srvAgent.Connect(ctx, t1, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cli := mcp.NewClient(&mcp.Implementation{Name: "mece-test", Version: "1.0"}, nil)
	sess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = sess.Close() }()

	res, err := sess.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(res.Tools) != 10 {
		names := make([]string, 0, len(res.Tools))
		for _, tl := range res.Tools {
			names = append(names, tl.Name)
		}
		t.Fatalf("expected exactly 10 MECE agent MCP tools, got %d: %v", len(res.Tools), names)
	}
	for _, tl := range res.Tools {
		if strings.HasPrefix(tl.Name, "_app_") {
			t.Fatalf("internal app tool %q must not leak into MCP tools/list", tl.Name)
		}
	}
	rawJSON, err := json.Marshal(res.Tools)
	if err != nil {
		t.Fatal(err)
	}
	if len(rawJSON) > 18000 {
		t.Fatalf("expected compact MECE MCP tools/list JSON (<= 18KB), got %d bytes", len(rawJSON))
	}

	// 2. Operator profile MUST expose exactly 12 MECE tools (+ security, publishSite).
	tbOp := newMECETestToolbox(t, "operator")
	if got := len(tbOp.ListTools()); got != 12 {
		t.Fatalf("expected exactly 12 MECE operator tools, got %d", got)
	}

	// 3. Unified verify tool handles nektarx1.* box receipt tokens gracefully (no unknown-prefix crash).
	out, err := tbAgent.ExecVerifyMECE(ctx, MCPVerifyInput{Action: "receipt", Token: "nektarx1.invalid-token"})
	if err != nil {
		t.Fatalf("ExecVerifyMECE(box): unexpected error: %v", err)
	}
	m, _ := out.(map[string]any)
	if m["kind"] != "box" || m["verdict"] != "red" {
		t.Fatalf("expected box receipt red verdict for invalid nektarx1 token, got %+v", m)
	}
}

func TestAppMutationToolsRequireOperatorOrUICapToken(t *testing.T) {
	ctx := context.Background()
	tb := newMECETestToolbox(t, "agent")

	// Unprivileged agent context WITHOUT operator auth or UICapToken MUST fail closed!
	agentCtx := WithCallerAuth(ctx, CallerAuth{Authenticated: true, IsOperator: false})

	if _, err := tb.ExecSwitchNetwork(agentCtx, SwitchNetworkInput{Network: "testnet"}); err == nil {
		t.Fatal("SECURITY REGRESSION: ExecSwitchNetwork succeeded without operator auth or UICapToken")
	}
	if _, err := tb.ExecUpdateSpendGuard(agentCtx, UpdateSpendGuardInput{MaxPerDaySats: 999999999}); err == nil {
		t.Fatal("SECURITY REGRESSION: ExecUpdateSpendGuard succeeded without operator auth or UICapToken")
	}
	if _, err := tb.ExecNodeMECE(agentCtx, MCPNodeInput{Action: "updateSpendGuard", MaxPerDaySats: 999999999}); err == nil {
		t.Fatal("SECURITY REGRESSION: node(updateSpendGuard) succeeded without operator auth or UICapToken")
	}

	// Valid UI capability token succeeds.
	capTok := tb.MintUIApprovalCapabilityToken()
	if _, err := tb.ExecUpdateSpendGuard(agentCtx, UpdateSpendGuardInput{
		MaxPerDaySats:   5000,
		MaxFeePerTxSats: 500,
		UICapToken:      capTok,
	}); err != nil {
		t.Fatalf("expected ExecUpdateSpendGuard with valid UICapToken to succeed, got: %v", err)
	}

	// Valid operator context succeeds without UICapToken.
	opCtx := WithCallerAuth(ctx, CallerAuth{Authenticated: true, IsOperator: true})
	if _, err := tb.ExecUpdateSpendGuard(opCtx, UpdateSpendGuardInput{
		MaxPerDaySats:   6000,
		MaxFeePerTxSats: 600,
	}); err != nil {
		t.Fatalf("expected ExecUpdateSpendGuard with operator auth to succeed, got: %v", err)
	}
}
