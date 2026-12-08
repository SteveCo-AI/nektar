package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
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

func TestDashboardFeedEndpointFiltersShardAndCommitHash(t *testing.T) {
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
	app, err := NewApp(mem, mkt, Config{ToolProfile: "memory", MarketDisabled: true})
	if err != nil {
		t.Fatal(err)
	}
	defer app.Close()

	res, err := app.mem.Remember(ctx, memory.RememberInput{
		Shard: "default",
		Text:  "Customer #4821 approved for $500 refund under policy v2.3",
	})
	if err != nil {
		t.Fatalf("Remember default: %v", err)
	}
	// Flood another shard beyond the 60-entry global cap to simulate background repo indexing.
	for i := range 70 {
		if _, err := app.mem.Remember(ctx, memory.RememberInput{
			Shard: "code-big",
			Text:  fmt.Sprintf("symbol func_%d in internal/pkg.go", i),
		}); err != nil {
			t.Fatalf("Remember code-big %d: %v", i, err)
		}
	}

	ts := httptest.NewServer(app.Handler())
	defer ts.Close()

	// 1. Filtering by ?memory=default must still find default#1 even with 70 newer entries in code-big.
	resp, err := http.Get(ts.URL + "/v1/feed?memory=default")
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/feed?memory=default failed: resp=%v err=%v", resp, err)
	}
	var out struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode feed: %v", err)
	}
	resp.Body.Close()
	if len(out.Entries) != 1 || !strings.Contains(fmt.Sprint(out.Entries[0]["text"]), "Customer #4821") {
		t.Fatalf("expected 1 default entry with Customer #4821, got: %+v", out.Entries)
	}

	// 2. Searching by commit hash prefix across all memories must locate default#1.
	prefix := res.CommitHash
	if len(prefix) > 8 {
		prefix = prefix[:8]
	}
	if prefix == "" {
		t.Fatalf("expected non-empty commitHash on RememberResult")
	}
	resp2, err := http.Get(ts.URL + "/v1/feed?q=" + prefix)
	if err != nil || resp2.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/feed?q=%s failed: resp=%v err=%v", prefix, resp2, err)
	}
	var out2 struct {
		Entries []map[string]any `json:"entries"`
	}
	if err := json.NewDecoder(resp2.Body).Decode(&out2); err != nil {
		t.Fatalf("decode feed2: %v", err)
	}
	resp2.Body.Close()
	if len(out2.Entries) == 0 || out2.Entries[0]["shard"] != "default" {
		t.Fatalf("expected commit prefix %q to match default#1, got: %+v", prefix, out2.Entries)
	}
}
