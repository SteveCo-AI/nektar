package memory

import (
	"context"
	"fmt"
	"testing"

	"github.com/kryptokrates/nektar/internal/codeindex"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestCodeIndexBatchCommitAndRecallFilter(t *testing.T) {
	ctx := context.Background()
	svc, _ := newHardeningService(t)

	// 1. Commit one real user note and 80 batched codeindex symbol fragments into a code-* shard.
	if _, err := svc.Remember(ctx, RememberInput{
		Shard: "ironman-swim",
		Path:  "notes/swim.md",
		Text:  "Keep heart rate under 138 bpm during the first 500m of the swim.",
	}); err != nil {
		t.Fatalf("Remember user note: %v", err)
	}

	reqs := make([]codeindex.CodeFragmentRequest, 80)
	for i := range reqs {
		reqs[i] = codeindex.CodeFragmentRequest{
			Shard:         "code-nektar-deadbeef",
			Path:          fmt.Sprintf("symbols/pkg/sym_%d.md", i),
			Text:          fmt.Sprintf("func Sym%d() handles internal index batching", i),
			Class:         "code_symbol",
			Source:        "codeindex:gotreesitter",
			CommitMessage: fmt.Sprintf("codeindex: sym_%d", i),
		}
	}
	seqs, err := svc.CommitCodeFragmentsBatch(ctx, "code-nektar-deadbeef", reqs)
	if err != nil {
		t.Fatalf("CommitCodeFragmentsBatch: %v", err)
	}
	if len(seqs) != 80 || seqs[0] <= 0 || seqs[79] <= 0 {
		t.Fatalf("expected 80 committed batch seqs, got len=%d first=%d last=%d", len(seqs), seqs[0], seqs[79])
	}

	// 2. Default unfiltered RecallAllShards MUST exclude code-* noise and return only user notes.
	shards, items, err := svc.RecallAllShards(ctx, RecallInput{AllowUnanchoredDraft: true, Limit: 20})
	if err != nil {
		t.Fatalf("RecallAllShards default: %v", err)
	}
	for _, sh := range shards {
		if sh == "code-nektar-deadbeef" {
			t.Fatalf("default RecallAllShards must exclude code-* shard, got shards=%v", shards)
		}
	}
	if len(items) == 0 {
		t.Fatalf("expected user note in default RecallAllShards, got 0 items")
	}

	// 3. Explicit IncludeCode=true OR explicit Shard="code-nektar-deadbeef" MUST return the code symbols.
	codeItems, err := svc.Recall(ctx, RecallInput{Shard: "code-nektar-deadbeef", AllowUnanchoredDraft: true, Limit: 10})
	if err != nil || len(codeItems) != 10 {
		t.Fatalf("explicit code-* Recall: expected 10 items, got len=%d err=%v", len(codeItems), err)
	}
	shardsWithCode, _, err := svc.RecallAllShards(ctx, RecallInput{AllowUnanchoredDraft: true, IncludeCode: true, Limit: 10})
	if err != nil {
		t.Fatalf("RecallAllShards IncludeCode: %v", err)
	}
	foundCode := false
	for _, sh := range shardsWithCode {
		if sh == "code-nektar-deadbeef" {
			foundCode = true
		}
	}
	if !foundCode {
		t.Fatalf("expected code-nektar-deadbeef when IncludeCode=true, got %v", shardsWithCode)
	}
}

func TestReconcilePendingAnchorsIdempotentDuplicate(t *testing.T) {
	ctx := context.Background()
	svc, db := newHardeningService(t)

	if _, err := svc.Remember(ctx, RememberInput{
		Shard:      "idem-shard",
		Text:       "Idempotent anchor recovery test fact",
		AutoAnchor: true,
	}); err != nil {
		t.Fatalf("Remember AutoAnchor: %v", err)
	}
	anchors, err := db.ListAnchors("idem-shard")
	if err != nil || len(anchors) != 1 {
		t.Fatalf("expected 1 anchor, got len=%d err=%v", len(anchors), err)
	}
	// Simulate race where pending_anchors still holds the exact already-recorded (shard, n, txid).
	if err := db.SavePendingAnchor(store.PendingAnchor{
		Shard:      "idem-shard",
		N:          anchors[0].N,
		RootHex:    anchors[0].RootHex,
		ChainedHex: anchors[0].ChainedHex,
		TxID:       anchors[0].TxID,
		Beef:       anchors[0].Beef,
	}); err != nil {
		t.Fatalf("SavePendingAnchor: %v", err)
	}
	if _, err := svc.ReconcilePendingAnchors(ctx); err != nil {
		t.Fatalf("ReconcilePendingAnchors must succeed idempotently without UNIQUE 1555, got: %v", err)
	}
	rem, _ := db.ListPendingAnchors()
	if len(rem) != 0 {
		t.Fatalf("expected stale duplicate pending anchor to be deleted, remaining=%d", len(rem))
	}
}
