package wallet

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type countingTipTracker struct {
	tip atomic.Uint32
}

func (c *countingTipTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return true, nil
}

func (c *countingTipTracker) CurrentHeight(context.Context) (uint32, error) {
	return c.tip.Load(), nil
}

type countingProofBroadcaster struct {
	proofCalls atomic.Int32
}

func (c *countingProofBroadcaster) Name() string { return "counting-proof" }

func (c *countingProofBroadcaster) Broadcast(context.Context, *transaction.Transaction) error {
	return nil
}

func (c *countingProofBroadcaster) Proof(context.Context, string) (*transaction.MerklePath, uint32, bool, error) {
	c.proofCalls.Add(1)
	return nil, 0, false, nil
}

func TestMonitorTipGatedCheckForProofsSkipsUnchangedTip(t *testing.T) {
	ctx := context.Background()
	tracker := &countingTipTracker{}
	tracker.tip.Store(978086)
	bcast := &countingProofBroadcaster{}

	eng, err := Open(Config{
		Dir:           t.TempDir(),
		InMemoryStore: false,
		Tracker:       tracker,
		Broadcaster:   bcast,
	})
	if err != nil {
		t.Fatalf("wallet.Open: %v", err)
	}
	defer eng.Close()

	// Seed two unproven transactions directly in wallet_txs.
	for _, txid := range []string{
		"1111111111111111111111111111111111111111111111111111111111111111",
		"2222222222222222222222222222222222222222222222222222222222222222",
	} {
		if _, err := eng.sqlDB.ExecContext(ctx,
			`INSERT INTO wallet_txs (reference, txid, status, description, created_at, updated_at) VALUES (?, ?, ?, 'test', 1, 1)`,
			"ref-"+txid[:8], txid, StatusUnproven,
		); err != nil {
			t.Fatalf("insert unproven tx: %v", err)
		}
	}

	mon := eng.Monitor()
	if _, err := mon.CheckForProofs(ctx); err != nil {
		t.Fatalf("CheckForProofs #1: %v", err)
	}
	if got := bcast.proofCalls.Load(); got != 2 {
		t.Fatalf("expected 2 proof lookups on first check, got %d", got)
	}

	// Second call at the SAME tip height MUST make 0 proof lookups!
	if _, err := mon.CheckForProofs(ctx); err != nil {
		t.Fatalf("CheckForProofs #2: %v", err)
	}
	if got := bcast.proofCalls.Load(); got != 2 {
		t.Fatalf("expected tip-gated CheckForProofs to make 0 lookups at unchanged tip, got total=%d", got)
	}

	// Advancing tip to 978087 unlocks fresh proof lookups.
	tracker.tip.Store(978087)
	if _, err := mon.CheckForProofs(ctx); err != nil {
		t.Fatalf("CheckForProofs #3: %v", err)
	}
	if got := bcast.proofCalls.Load(); got != 4 {
		t.Fatalf("expected 2 fresh proof lookups after tip advance, got total=%d", got)
	}
}

func TestEngineMarkNoSendSubmittedPromotesToUnproven(t *testing.T) {
	ctx := context.Background()
	eng, err := Open(Config{
		Dir:           t.TempDir(),
		InMemoryStore: false,
	})
	if err != nil {
		t.Fatalf("wallet.Open: %v", err)
	}
	defer eng.Close()

	txidNoSend := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	txidCompleted := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := eng.sqlDB.ExecContext(ctx,
		`INSERT INTO wallet_txs (reference, txid, status, description, created_at, updated_at) VALUES (?, ?, ?, 'nosend', 1, 1), (?, ?, ?, 'completed', 1, 1)`,
		"ref-ns", txidNoSend, StatusNoSend,
		"ref-done", txidCompleted, StatusCompleted,
	); err != nil {
		t.Fatalf("seed wallet_txs: %v", err)
	}

	if err := eng.MarkNoSendSubmitted(ctx, txidNoSend); err != nil {
		t.Fatalf("MarkNoSendSubmitted: %v", err)
	}
	if err := eng.MarkNoSendSubmitted(ctx, txidCompleted); err != nil {
		t.Fatalf("MarkNoSendSubmitted completed: %v", err)
	}

	var stNoSend, stCompleted string
	if err := eng.sqlDB.QueryRowContext(ctx, `SELECT status FROM wallet_txs WHERE txid = ?`, txidNoSend).Scan(&stNoSend); err != nil {
		t.Fatal(err)
	}
	if err := eng.sqlDB.QueryRowContext(ctx, `SELECT status FROM wallet_txs WHERE txid = ?`, txidCompleted).Scan(&stCompleted); err != nil {
		t.Fatal(err)
	}
	if stNoSend != StatusUnproven {
		t.Fatalf("expected nosend tx promoted to %q, got %q", StatusUnproven, stNoSend)
	}
	if stCompleted != StatusCompleted {
		t.Fatalf("expected completed tx unchanged (%q), got %q", StatusCompleted, stCompleted)
	}
}
