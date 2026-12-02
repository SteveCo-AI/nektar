package memory

import (
	"context"
	"errors"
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

func TestRecallAllShardsExcludePrefixesAndContextCancel(t *testing.T) {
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

	for _, tc := range []struct {
		shard string
		text  string
	}{
		{"canary", "Mainnet canary verified Runar anchor"},
		{"code-nektar-abc123", "Mainnet canary verified inside code index"},
		{"repo-internal", "Mainnet canary verified inside repo index"},
	} {
		if _, err := svc.Remember(ctx, RememberInput{Shard: tc.shard, Text: tc.text, Public: true, AutoAnchor: true}); err != nil {
			t.Fatalf("Remember %s: %v", tc.shard, err)
		}
	}

	shards, items, err := svc.RecallAllShards(ctx, RecallInput{
		Query:                "Mainnet canary",
		ExcludeShardPrefixes: []string{"repo-", "code-"},
	})
	if err != nil {
		t.Fatalf("RecallAllShards excluded query: %v", err)
	}
	if len(shards) != 1 || shards[0] != "canary" || len(items) != 1 || items[0].Shard != "canary" {
		t.Fatalf("expected only canary shard after excluding repo-/code-, got shards=%+v items=%+v", shards, items)
	}

	shards, items, err = svc.RecallAllShards(ctx, RecallInput{
		ExcludeShardPrefixes: []string{"repo-", "code-"},
	})
	if err != nil {
		t.Fatalf("RecallAllShards excluded full scan: %v", err)
	}
	if len(shards) != 1 || shards[0] != "canary" || len(items) != 1 || items[0].Shard != "canary" {
		t.Fatalf("expected only canary shard on full scan, got shards=%+v items=%+v", shards, items)
	}

	cCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := svc.Recall(cCtx, RecallInput{Shard: "canary"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected Recall to honor canceled context, got err=%v", err)
	}
}
