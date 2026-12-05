package store

import (
	"testing"
	"time"
)

func TestStoreMigrationsV6V7V8(t *testing.T) {
	db, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// v6: distill cursors, quarantine, fragment distilled/ontology_id, sell_listings allow_raw/dynamic_pricing_json.
	if err := db.SetDistillCursor("work", 5); err != nil {
		t.Fatalf("SetDistillCursor: %v", err)
	}
	if got, err := db.GetDistillCursor("work"); err != nil || got != 5 {
		t.Fatalf("GetDistillCursor = %d, %v", got, err)
	}
	if err := db.RecordDistillQuarantine(DistillQuarantineRecord{
		Shard: "work", Seq: 3, RuleID: "openai-api-key", ContentHash: "deadbeef",
	}); err != nil {
		t.Fatalf("RecordDistillQuarantine: %v", err)
	}
	if n, err := db.CountDistillQuarantine(); err != nil || n != 1 {
		t.Fatalf("CountDistillQuarantine = %d, %v", n, err)
	}

	rec, _, err := db.AppendFragment(FragmentRecord{
		Shard:      "market-ops",
		HDP:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Leaf:       "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		Data:       []byte("distilled ops fact"),
		Provenance: []byte("{}"),
		Public:     true,
		Distilled:  true,
		OntologyID: "ont-ops-1",
		CreatedAt:  time.Now().Unix(),
	})
	if err != nil {
		t.Fatalf("AppendFragment: %v", err)
	}
	gotFrag, err := db.GetFragment("market-ops", rec.Seq)
	if err != nil || !gotFrag.Distilled || gotFrag.OntologyID != "ont-ops-1" {
		t.Fatalf("GetFragment distilled/ontology mismatch: %+v err=%v", gotFrag, err)
	}

	if err := db.SaveSellListing(SellListing{
		Shard:              "market-ops",
		Domains:            []string{"ops"},
		PriceSats:          50,
		OntologyID:         "ont-ops-1",
		AllowRaw:           false,
		DynamicPricingJSON: []byte(`{"enabled":true,"floorSats":25,"ceilingSats":200,"currentPriceSats":50}`),
		Active:             true,
	}); err != nil {
		t.Fatalf("SaveSellListing: %v", err)
	}
	listings, err := db.ListSellListings()
	if err != nil || len(listings) != 1 || listings[0].OntologyID != "ont-ops-1" || len(listings[0].DynamicPricingJSON) == 0 {
		t.Fatalf("ListSellListings mismatch: %+v err=%v", listings, err)
	}

	// v13: network- & role-scoped 6D reputation attestations, monotonic seq, txid anti-reuse, and lineage.
	if err := db.SaveReputationAttestation(ReputationAttestationRow{
		Net:             "testnet",
		AttestHash:      "1111",
		Seq:             1,
		Role:            "buyer_rates_seller",
		IssuerPub:       "02aa",
		SubjectPub:      "02bb",
		OntologyID:      "ont-ops-1",
		DealID:          "deal-1",
		DealReceiptHash: "2222",
		PaymentTxID:     "abcd1234",
		PaymentVout:     0,
		SettledSats:     50000,
		Token:           "nektarrep2.abc",
		AccBP:           9000,
		CompositeBP:     8800,
	}); err != nil {
		t.Fatalf("SaveReputationAttestation seq=1: %v", err)
	}
	// Upgrade seq=2 succeeds, whereas stale seq=1 rollback is rejected!
	if err := db.SaveReputationAttestation(ReputationAttestationRow{
		Net:             "testnet",
		AttestHash:      "1112",
		Seq:             2,
		Role:            "buyer_rates_seller",
		IssuerPub:       "02aa",
		SubjectPub:      "02bb",
		OntologyID:      "ont-ops-1",
		DealID:          "deal-1",
		DealReceiptHash: "2222",
		PaymentTxID:     "abcd1234",
		PaymentVout:     0,
		SettledSats:     50000,
		Token:           "nektarrep2.def",
		AccBP:           9000,
		PredBP:          2000,
		CompositeBP:     6000,
	}); err != nil {
		t.Fatalf("SaveReputationAttestation seq=2: %v", err)
	}
	if err := db.SaveReputationAttestation(ReputationAttestationRow{
		Net:             "testnet",
		AttestHash:      "1111",
		Seq:             1,
		Role:            "buyer_rates_seller",
		IssuerPub:       "02aa",
		SubjectPub:      "02bb",
		OntologyID:      "ont-ops-1",
		DealID:          "deal-1",
		DealReceiptHash: "2222",
		Token:           "nektarrep2.abc",
		CompositeBP:     8800,
	}); err == nil {
		t.Fatal("expected ErrStaleOrConflictingAttestation on seq=1 rollback")
	}
	// Payment outpoint reuse across a second fake DealReceiptHash must fail closed.
	if err := db.SaveReputationAttestation(ReputationAttestationRow{
		Net:             "testnet",
		AttestHash:      "1113",
		Seq:             1,
		Role:            "buyer_rates_seller",
		IssuerPub:       "02aa",
		SubjectPub:      "02bb",
		OntologyID:      "ont-ops-1",
		DealID:          "deal-fake-2",
		DealReceiptHash: "3333",
		PaymentTxID:     "abcd1234",
		PaymentVout:     0,
		SettledSats:     50000,
		Token:           "nektarrep2.fake",
		CompositeBP:     9500,
	}); err == nil {
		t.Fatal("expected ErrDuplicatePaymentAttestation on recycled payment outpoint")
	}
	// Buyer-role vector never leaks into Seller-role GetReputation6D!
	if err := db.UpsertReputation6D(Reputation6DRow{
		Net:          "testnet",
		SubjectPub:   "02buyeronly",
		OntologyID:   "ont-ops-1",
		SubjectRole:  RepSubjectBuyer,
		CompositeBP:  9100,
		EigenTrustBP: 8000,
	}); err != nil {
		t.Fatalf("UpsertReputation6D buyer: %v", err)
	}
	if _, err := db.GetReputation6D("02buyeronly", "ont-ops-1"); err == nil {
		t.Fatal("expected Buyer-only 6D row NOT to appear in Seller GetReputation6D")
	}
	if err := db.UpsertReputation6D(Reputation6DRow{
		Net:               "testnet",
		SubjectPub:        "02bb",
		OntologyID:        "ont-ops-1",
		SubjectRole:       RepSubjectSeller,
		AccBP:             9000,
		EigenTrustBP:      8500,
		CompositeBP:       8800,
		DirectDeals:       1,
		AttestCount:       1,
		SettledVolumeSats: 50000,
	}); err != nil {
		t.Fatalf("UpsertReputation6D: %v", err)
	}
	v, err := db.GetReputation6D("02bb", "ont-ops-1")
	if err != nil || v.CompositeBP != 8800 || v.EigenTrustBP != 8500 || v.SettledVolumeSats != 50000 {
		t.Fatalf("GetReputation6D mismatch: %+v err=%v", v, err)
	}
	if err := db.RecordDealOutcome(DealOutcomeRow{DealID: "deal-1", SubjectPub: "02bb", OntologyID: "ont-ops-1", ExitCode: 0}); err != nil {
		t.Fatalf("RecordDealOutcome: %v", err)
	}

	// v8: economics events & summary.
	_ = db.RecordEconomicsEvent(EconomicsEventRow{Kind: "tokens_saved", TokensSaved: 30000})
	_ = db.RecordEconomicsEvent(EconomicsEventRow{Kind: "deal_buy", SatsDelta: -50})
	_ = db.RecordEconomicsEvent(EconomicsEventRow{Kind: "deal_sell", SatsDelta: 120})
	_ = db.RecordEconomicsEvent(EconomicsEventRow{Kind: "work_earn", SatsDelta: 40})
	sum, err := db.SummarizeEconomics(0)
	if err != nil {
		t.Fatalf("SummarizeEconomics: %v", err)
	}
	if sum.TokensSaved != 30000 || sum.EarnedSats != 160 || sum.SpentSats != 50 || sum.NetSats != 110 || sum.FactsBought != 1 || sum.FactsSold != 1 || sum.WorkBounties != 1 {
		t.Fatalf("unexpected economics summary: %+v", sum)
	}
}
