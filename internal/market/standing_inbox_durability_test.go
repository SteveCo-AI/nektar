package market

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestStandingOrderDurableInboxReplaysAfterRestart(t *testing.T) {
	ctx := context.Background()
	dbPath := t.TempDir() + "/nektar.sqlite"

	// Phase 1: create standing order state and enqueue durable inbox events while worker is offline
	// (simulating crash immediately after enqueueing before goroutine drains).
	db1, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	port1, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	mem1, err := memory.New(db1, port1, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	eng1 := NewEngine(mem1, DefaultPolicy())

	orderID := "so-durable-replay-1"
	now := time.Now().Unix()
	st := StandingOrderState{
		OrderID:       orderID,
		WaitingSeq:    1,
		Status:        "watching",
		Domains:       []string{"ops"},
		MaxSats:       100,
		MaxFills:      1,
		ExpiresAtUnix: now + 3600,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	if err := eng1.saveStandingOrderState(st); err != nil {
		t.Fatal(err)
	}
	if err := eng1.upsertStandingOrderIndex(st); err != nil {
		t.Fatal(err)
	}
	// Enqueue an offer (too expensive -> counted in OffersSeen) followed by a cancel control event.
	if _, err := eng1.enqueueStandingOrderEvent(orderID, standingOrderEvent{
		Kind:  "offer",
		Offer: &bstack.OfferAd{OfferID: "off-crash-1", Domains: []string{"ops"}, PriceSats: 999999},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := eng1.enqueueStandingOrderEvent(orderID, standingOrderEvent{
		Kind:   "cancel",
		Reason: "replayed-after-restart",
	}); err != nil {
		t.Fatal(err)
	}
	_ = port1.Close()
	_ = db1.Close()

	// Phase 2: boot a fresh Engine + WorkflowClient on the same SQLite DB; resumePersistedState must
	// drain the durable inbox and apply BOTH the offer and cancel events in order!
	db2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	port2, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer port2.Close()
	mem2, err := memory.New(db2, port2, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	eng2 := NewEngine(mem2, DefaultPolicy())
	wc2, err := eng2.StartWorkflows(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.CloseWorkflows() }()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := wc2.StandingOrderStatus(ctx, orderID)
		if gErr == nil && cur != nil && cur.Status == "cancelled" {
			if cur.OffersSeen != 1 || cur.Error != "replayed-after-restart" {
				t.Fatalf("expected OffersSeen=1 and cancel reason preserved, got %+v", cur)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	cur, _ := wc2.StandingOrderStatus(ctx, orderID)
	t.Fatalf("standing order did not replay durable inbox events after restart: %+v", cur)
}

func TestStandingOrderDurableInboxNeverEvictsControlEvents(t *testing.T) {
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
	eng := NewEngine(mem, DefaultPolicy())

	orderID := "so-control-priority"
	if _, err := eng.enqueueStandingOrderEvent(orderID, standingOrderEvent{
		Kind:   "cancel",
		Reason: "must-survive-offer-flood",
	}); err != nil {
		t.Fatal(err)
	}
	for i := range maxStandingInboxEvents + 25 {
		if _, err := eng.enqueueStandingOrderEvent(orderID, standingOrderEvent{
			Kind:  "offer",
			Offer: &bstack.OfferAd{OfferID: fmt.Sprintf("off-%d", i)},
		}); err != nil {
			t.Fatal(err)
		}
	}
	evs, err := eng.peekStandingOrderEvents(orderID, 0)
	if err != nil {
		t.Fatal(err)
	}
	foundCancel := false
	for _, ev := range evs {
		if ev.Kind == "cancel" && ev.Reason == "must-survive-offer-flood" {
			foundCancel = true
			break
		}
	}
	if !foundCancel {
		t.Fatalf("cancel control event was evicted by offer flood (len=%d)", len(evs))
	}
}
