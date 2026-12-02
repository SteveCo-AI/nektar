package memory

import (
	"context"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestRecallAllShardsHonorsMemoryField(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer db.Close()

	port, err := chain.Open(ctx, chain.Config{Network: "memory"})
	if err != nil {
		t.Fatalf("chain.Open: %v", err)
	}
	defer port.Close()

	svc, err := New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), Config{})
	if err != nil {
		t.Fatalf("memory.New: %v", err)
	}
	defer svc.Close()

	if _, err := svc.Remember(ctx, RememberInput{Shard: "alpha", Text: "alpha secret fact", AutoAnchor: true}); err != nil {
		t.Fatalf("Remember alpha: %v", err)
	}
	if _, err := svc.Remember(ctx, RememberInput{Shard: "beta", Text: "beta unrelated fact", AutoAnchor: true}); err != nil {
		t.Fatalf("Remember beta: %v", err)
	}

	shards, items, err := svc.RecallAllShards(ctx, RecallInput{Memory: "alpha"})
	if err != nil {
		t.Fatalf("RecallAllShards(Memory=alpha): %v", err)
	}
	if len(shards) != 1 || shards[0] != "alpha" {
		t.Fatalf("expected only [alpha] shard, got %+v", shards)
	}
	if len(items) != 1 || items[0].Shard != "alpha" {
		t.Fatalf("expected only 1 fragment from alpha, got %+v", items)
	}
}
