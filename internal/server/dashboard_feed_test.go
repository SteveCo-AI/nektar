package server

import (
	"context"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestDashboardFeedDecryptsLocalCLKAForOperatorOnly(t *testing.T) {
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
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	mkt := market.NewEngine(mem, nil)
	app, err := NewApp(mem, mkt, Config{
		APIToken:       "agent-tok",
		OperatorToken:  "op-tok",
		ToolProfile:    "memory",
		MarketDisabled: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	const secretNote = "Customer #4821 approved for $500 refund under policy v2.3"
	if _, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "default",
		Text:  secretNote,
	}); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	// Operator caller sees readable decrypted preview on their local dashboard feed.
	opCtx := context.WithValue(ctx, callerAuthKey{}, CallerAuth{IsOperator: true, Authenticated: true})
	opState := app.BuildDashboardState(opCtx, "http://127.0.0.1:18430")
	opFeed, _ := opState["feed"].([]map[string]any)
	foundOp := false
	for _, row := range opFeed {
		if row["shard"] == "default" {
			txt, _ := row["text"].(string)
			if strings.Contains(txt, "Customer #4821") {
				foundOp = true
			}
		}
	}
	if !foundOp {
		t.Fatalf("expected operator dashboard feed to decrypt local CLKA preview, got: %+v", opFeed)
	}

	// Non-operator caller MUST stay redacted (fail-closed).
	agentCtx := context.WithValue(ctx, callerAuthKey{}, CallerAuth{IsOperator: false, Authenticated: true})
	agentState := app.BuildDashboardState(agentCtx, "http://127.0.0.1:18430")
	agentFeed, _ := agentState["feed"].([]map[string]any)
	for _, row := range agentFeed {
		if row["shard"] == "default" {
			txt, _ := row["text"].(string)
			if strings.Contains(txt, "Customer #4821") {
				t.Fatalf("non-operator dashboard feed leaked CLKA plaintext: %q", txt)
			}
		}
	}

	// Memory-mode loop must expose the 4-stage remember -> anchor -> prove -> verify flow.
	loopMap, _ := opState["loop"].(map[string]any)
	steps, _ := loopMap["steps"].([]map[string]any)
	if len(steps) != 4 || steps[0]["name"] != "remember" || steps[3]["name"] != "verify" {
		t.Fatalf("expected 4-step memory loop (remember..verify), got: %+v", loopMap)
	}
}
