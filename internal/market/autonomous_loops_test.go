package market

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestAutonomousSleepCycle_CedarSellGateAndSecretBlock(t *testing.T) {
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
	mem, err := memory.New(db, port, nil, nil, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pol := DefaultPolicy()
	pol.SellerApproved = true
	eng := NewEngine(mem, pol)
	disc := discovery.New(mem, nil, nil)
	br := NewBroker(mem, eng, disc, BrokerConfig{IsHub: true})
	defer br.Stop()

	// 1. ArmSell MUST fail closed when a shard contains a leaked API secret!
	_, err = mem.Remember(ctx, memory.RememberInput{
		Shard:  "secret-leak",
		Text:   "Production Anthropic key sk-ant-api03-1234567890abcdef1234567890abcdef1234567890",
		Public: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, armErr := br.ArmSell(ctx, SellInput{
		Shard:     "secret-leak",
		Domains:   []string{"ops"},
		PriceSats: 50,
		AllowRaw:  true,
	}); armErr == nil {
		t.Fatal("expected ArmSell to fail closed on shard containing secret")
	}

	// 2. Write a clean private working fact and run SleepCycle -> promotes to market-ops (Distilled=true) and auto-lists!
	_, err = mem.Remember(ctx, memory.RememberInput{
		Shard: "dev-notes",
		Text:  "BSV SPV verification checks Merkle paths offline against block headers without trusting an RPC server.",
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := eng.RunSleepCycle(ctx, SleepCycleInput{
		Shards:     []string{"dev-notes"},
		AutoAnchor: true,
		AutoList:   true,
		Force:      true,
	})
	if err != nil {
		t.Fatalf("RunSleepCycle: %v", err)
	}
	if st.Status != "completed" || st.TotalDistilled != 1 {
		t.Fatalf("expected completed sleep cycle with 1 distilled fact, got %+v", st)
	}

	// 3. Verify autoQuoteWant quotes market-ops (Distilled=true) with AllowRaw=false!
	listings, err := db.ListSellListings()
	if err != nil || len(listings) != 1 || listings[0].Shard != "market-ops" || listings[0].AllowRaw {
		t.Fatalf("expected auto-listed market-ops with AllowRaw=false, got %+v err=%v", listings, err)
	}
}

func TestBilateralAttestationMangleTrustAndOutcomeUpdate(t *testing.T) {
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
	mem, err := memory.New(db, port, nil, nil, memory.Config{})
	if err != nil {
		t.Fatal(err)
	}

	buyerEng := NewEngine(mem, DefaultPolicy())
	sellerDB, _ := store.Open(":memory:")
	defer sellerDB.Close()
	sellerPort, _ := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir()})
	defer sellerPort.Close()
	sellerMem, _ := memory.New(sellerDB, sellerPort, nil, nil, memory.Config{})
	sellerEng := NewEngine(sellerMem, DefaultPolicy())

	now := time.Now().Unix()
	dr := DealReceipt{
		Version:       1,
		DealID:        "deal-rep-1",
		OfferID:       "off-rep-1",
		BuyerPub:      buyerEng.salePubHex(),
		SellerPub:     sellerEng.salePubHex(),
		Domains:       []string{"ops"},
		PriceSats:     50,
		PaymentTxID:   strings.Repeat("a", 64),
		KeyCommitment: strings.Repeat("b", 64),
		FragmentLeaf:  strings.Repeat("c", 64),
		SettledAt:     now,
	}
	if err := SignDealReceiptSeller(ctx, sellerEng.salePubHex(), sellerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptSeller: %v", err)
	}
	if err := SignDealReceiptBuyer(ctx, buyerEng.salePubHex(), buyerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptBuyer: %v", err)
	}

	scores := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
		SellerPub: sellerEng.salePubHex(), OntologyID: "ont-ops-test",
		SPVVerified: true, MPEVerified: true, HasEvidenceSpans: true, HasPinnedOntology: true, SellerBonded: true,
	})
	tok, err := buyerEng.EmitPostDealAttestation(ctx, reputation.RoleBuyerRatesSeller, dr, "ont-ops-test", scores, []string{"ops"})
	if err != nil || !strings.HasPrefix(tok, reputation.TokenPrefix) {
		t.Fatalf("EmitPostDealAttestation: tok=%q err=%v", tok, err)
	}

	eval, vecs, err := EvaluateTrustForOntology(db, buyerEng.salePubHex(), "ont-ops-test", buyerEng.Policy(), nil, nil)
	if err != nil {
		t.Fatalf("EvaluateTrustForOntology: %v", err)
	}
	sellerPubLower := strings.ToLower(sellerEng.salePubHex())
	if !eval.TrustedSellers[sellerPubLower] {
		t.Fatalf("expected seller to be Mangle trusted_seller after verified clean deal, vec=%+v", vecs[sellerPubLower])
	}
}
