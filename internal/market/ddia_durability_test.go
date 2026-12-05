package market

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestDealRevisionFencingAndTerminalMonotonicity(t *testing.T) {
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Initial insert gets revision=1.
	if err := db.SaveDeal(store.DealRecord{DealID: "d-fence", Role: "buyer", Status: "open"}); err != nil {
		t.Fatalf("initial SaveDeal: %v", err)
	}
	r1, err := db.GetDeal("d-fence")
	if err != nil || r1.Revision != 1 {
		t.Fatalf("expected revision 1, got %+v err=%v", r1, err)
	}

	// Advance to revision=2 via SaveDealWithObligations.
	r1.Status = "paid_awaiting_reveal"
	if err := db.SaveDealWithObligations(r1); err != nil {
		t.Fatalf("SaveDealWithObligations rev 1->2: %v", err)
	}
	r2, _ := db.GetDeal("d-fence")
	if r2.Revision != 2 {
		t.Fatalf("expected revision 2, got %d", r2.Revision)
	}

	// Stale writer still holding revision=1 MUST fail with ErrStaleDealRevision (DDIA Ch. 9 fencing token).
	stale := r1
	stale.Status = "expired"
	if err := db.SaveDealWithObligations(stale); !errors.Is(err, store.ErrStaleDealRevision) {
		t.Fatalf("expected ErrStaleDealRevision for stale revision=1, got %v", err)
	}

	// Settle at revision=2 -> revision=3.
	r2.Status = "settled"
	r2.CounterpartyPub = "02aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	r2.PriceSats = 25
	if err := db.SettleDealAndFulfillObligations(r2, nil, nil); err != nil {
		t.Fatalf("SettleDealAndFulfillObligations: %v", err)
	}

	// Attempting to regress a 'settled' deal to 'expired' (even with Revision=0 or Revision=99) MUST fail closed.
	if err := db.SaveDeal(store.DealRecord{DealID: "d-fence", Role: "buyer", Status: "expired", Revision: 99}); !errors.Is(err, store.ErrStaleDealRevision) {
		t.Fatalf("expected ErrStaleDealRevision preventing settled->expired regression, got %v", err)
	}
	cur, _ := db.GetDeal("d-fence")
	if cur.Status != "settled" {
		t.Fatalf("settled deal regressed to %q", cur.Status)
	}

	// ProjectSettledDealsBatch MUST be idempotent for already-settled deals without regressing status.
	if err := db.ProjectSettledDealsBatch([]store.DealRecord{{
		DealID:          "d-fence",
		Role:            "buyer",
		Status:          "settled",
		CounterpartyPub: r2.CounterpartyPub,
		PriceSats:       25,
	}}); err != nil {
		t.Fatalf("ProjectSettledDealsBatch: %v", err)
	}
	afterBatch, _ := db.GetDeal("d-fence")
	if afterBatch.Status != "settled" {
		t.Fatalf("expected settled status preserved after ProjectSettledDealsBatch, got %+v", afterBatch)
	}
}

func TestStandingOrderDedupsOffersAcrossRebootRecovery(t *testing.T) {
	mem := newTestMemory(t)
	eng1 := NewEngine(mem, DefaultPolicy())
	wc1, err := eng1.StartWorkflows(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}

	orderID := "so-reboot-dedup-1"
	if _, err := wc1.StartStandingOrderAsync(context.Background(), orderID, StandingOrderInput{
		OrderID: orderID,
		Domains: []string{"ops"},
		Query:   "reboot dedup test",
		MaxSats: 10,
		TTL:     time.Hour,
	}); err != nil {
		t.Fatalf("StartStandingOrderAsync: %v", err)
	}

	for i := 1; i <= 2; i++ {
		off := bstack.OfferAd{
			OfferID:   "off-high-" + string(rune('0'+i)),
			Domains:   []string{"ops"},
			PriceSats: 9999,
		}
		if _, err := wc1.SignalStandingOrderOffer(context.Background(), orderID, off); err != nil {
			t.Fatalf("signal offer %d: %v", i, err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := wc1.StandingOrderStatus(context.Background(), orderID); err == nil && st.OffersSeen == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = eng1.CloseWorkflows()

	// Reboot a fresh Engine on the same SQLite DB; watching StandingOrder resumes automatically!
	eng2 := NewEngine(mem, DefaultPolicy())
	wc2, err := eng2.StartWorkflows(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = eng2.CloseWorkflows() }()

	if _, err := wc2.SignalStandingOrderOffer(context.Background(), orderID, bstack.OfferAd{
		OfferID:   "off-high-3",
		Domains:   []string{"ops"},
		PriceSats: 9999,
	}); err != nil {
		t.Fatalf("signal offer 3: %v", err)
	}
	if _, err := wc2.SignalStandingOrderOffer(context.Background(), orderID, bstack.OfferAd{
		OfferID:   "off-high-1",
		Domains:   []string{"ops"},
		PriceSats: 9999,
	}); err != nil {
		t.Fatalf("signal duplicate offer 1: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := wc2.StandingOrderStatus(context.Background(), orderID); err == nil && st.OffersSeen == 3 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := wc2.CancelStandingOrder(context.Background(), orderID, "done-reboot"); err != nil {
		t.Fatalf("CancelStandingOrder: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, err := wc2.StandingOrderStatus(context.Background(), orderID)
		if err == nil && st.Status == "cancelled" {
			if st.OffersSeen != 3 {
				t.Fatalf("expected OffersSeen=3 (with duplicate off-high-1 deduped across reboot), got %d", st.OffersSeen)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	st, _ := wc2.StandingOrderStatus(context.Background(), orderID)
	t.Fatalf("standing order did not reach cancelled after reboot; state=%+v", st)
}
