package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/market"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestExecIngest_SecurityGate_SellCapsuleAndExport(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "nektar.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()

	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = port.Close() }()

	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mem.Close() }()

	disc := discovery.New(mem, nil, nil)
	mkt := market.NewEngine(mem, market.DefaultPolicy())
	broker := market.NewBroker(mem, mkt, disc, market.BrokerConfig{Handle: "seller@nektar.run"})
	tb := NewToolbox(mem, mkt, broker, disc, nil, "agent")

	vault := t.TempDir()
	if err := os.WriteFile(filepath.Join(vault, "guide.md"), []byte("# SQLite WAL Runbook\n\nConfigure PRAGMA journal_mode = WAL and busy_timeout = 5000 for reliable concurrent reads."), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vault, "slides.pdf"), []byte("%PDF-1.7\x00\x01\x02slides"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Non-operator HTTP caller MUST be denied local filesystem ingestion.
	unprivCtx := WithCallerAuth(ctx, CallerAuth{
		Authenticated: true,
		IsOperator:    false,
	})
	if _, err := tb.ExecIngest(unprivCtx, IngestToolInput{Source: vault, Repo: "unpriv"}); err == nil || !strings.Contains(err.Error(), "operator token required") {
		t.Fatalf("expected non-operator HTTP local path denial, got %v", err)
	}

	// 2. Local MCP / operator call with sell:true + exportPath scrubs, commits, arms listing, and writes .nkt!
	exportDst := filepath.Join(t.TempDir(), "wal-runbook.nkt")
	out, err := tb.ExecIngest(ctx, IngestToolInput{
		Source:     vault,
		Repo:       "wal-runbook",
		Sell:       true,
		Domains:    []string{"ops"},
		PriceSats:  75,
		ExportPath: exportDst,
	})
	if err != nil {
		t.Fatalf("ExecIngest(sell:true): %v", err)
	}
	resMap, ok := out.(map[string]any)
	if !ok {
		t.Fatalf("expected map output for sell:true, got %T", out)
	}
	if resMap["exportedFile"] != exportDst {
		t.Fatalf("expected exportedFile=%s, got %v", exportDst, resMap["exportedFile"])
	}
	st, err := os.Stat(exportDst)
	if err != nil || st.Size() == 0 {
		t.Fatalf("expected non-empty .nkt file at %s, err=%v", exportDst, err)
	}
}
