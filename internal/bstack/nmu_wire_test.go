package bstack

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"

	"github.com/kryptokrates/nektar/internal/nmu"
)

func TestNMUWireValidationAndLookup(t *testing.T) {
	priv, _ := ec.NewPrivateKey()
	pubHex := hex.EncodeToString(priv.PubKey().Compressed())
	ontA := "1111111111111111111111111111111111111111111111111111111111111111"
	leaf := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	edgesRoot := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	now := time.Now()

	// 1. Valid NMU-1 WantAd passes ValidateMarketPayload; invalid enum fails closed.
	want := WantAd{
		WantID:            "w-nmu-1",
		Pub:               pubHex,
		Net:               "testnet",
		Domains:           []string{"ops"},
		Query:             "go 1.27 utxo stalls",
		OntologyID:        ontA,
		MaxSats:           500,
		MinGrade:          "A",
		MaxSatsPer1kUnits: 5000,
		FreshnessClass:    "versioned",
		RequiredRights:    "distill_resellable",
		PricingMode:       "spot",
		Revision:          1,
		Exp:               now.Add(time.Hour).UnixMilli(),
	}
	wSig, _ := SignArtifact(priv, want)
	wPayload, _ := NewWantPayload(SignedWant{Want: want, Sig: wSig})
	if err := ValidateMarketPayload(wPayload, "testnet", LaneOf("testnet", "ops"), now); err != nil {
		t.Fatalf("valid NMU want rejected: %v", err)
	}

	badWant := want
	badWant.MinGrade = "Z"
	bwSig, _ := SignArtifact(priv, badWant)
	bwPayload, _ := NewWantPayload(SignedWant{Want: badWant, Sig: bwSig})
	if err := ValidateMarketPayload(bwPayload, "testnet", LaneOf("testnet", "ops"), now); err == nil {
		t.Fatal("expected invalid minGrade to fail validation")
	}

	// 2. Spoofed satsPer1kUnits on OfferAd fails closed; Grade S without feedUrl fails closed.
	offerA := OfferAd{
		OfferID:        "off-grade-a",
		WantID:         "w-nmu-1",
		Pub:            pubHex,
		BuyerPub:       pubHex,
		Net:            "testnet",
		Domains:        []string{"ops"},
		PriceSats:      50,
		Grade:          "A",
		UnitCount:      10,
		SatsPer1kUnits: nmu.ComputeSatsPer1kUnits(50, 10), // 5000
		FreshnessClass: "versioned",
		SubjectVersion: "go-1.27.4",
		UsageRights:    "distill_resellable",
		PricingMode:    "spot",
		Shard:          "market-ops",
		Leaf:           leaf,
		OntologyID:     ontA,
		EdgesRoot:      edgesRoot,
		Revision:       1,
		Exp:            now.Add(time.Hour).UnixMilli(),
	}
	oSig, _ := SignArtifact(priv, offerA)
	oPayload, _ := NewOfferPayload(SignedOffer{Offer: offerA, Sig: oSig})
	if err := ValidateMarketPayload(oPayload, "testnet", LaneOf("testnet", "ops"), now); err != nil {
		t.Fatalf("valid Grade A offer rejected: %v", err)
	}

	tamperedOffer := offerA
	tamperedOffer.SatsPer1kUnits = 100 // spoofed
	tSig, _ := SignArtifact(priv, tamperedOffer)
	tPayload, _ := NewOfferPayload(SignedOffer{Offer: tamperedOffer, Sig: tSig})
	if err := ValidateMarketPayload(tPayload, "testnet", LaneOf("testnet", "ops"), now); err == nil {
		t.Fatal("expected spoofed satsPer1kUnits offer to fail validation")
	}

	deadGradeS := offerA
	deadGradeS.Grade = "S"
	deadGradeS.FeedURL = ""
	dsSig, _ := SignArtifact(priv, deadGradeS)
	dsPayload, _ := NewOfferPayload(SignedOffer{Offer: deadGradeS, Sig: dsSig})
	if err := ValidateMarketPayload(dsPayload, "testnet", LaneOf("testnet", "ops"), now); err == nil {
		t.Fatal("expected Grade S without feedUrl to fail validation")
	}

	// 3. Grade A vs Grade C vs Subscription Grade S OfferAds in ls_nektar lookup filtering.
	offerC := offerA
	offerC.OfferID = "off-grade-c"
	offerC.Grade = "C"
	offerC.UnitCount = 1
	offerC.PriceSats = 40
	offerC.SatsPer1kUnits = nmu.ComputeSatsPer1kUnits(40, 1) // 40000
	offerC.UsageRights = "inference_only"
	ocSig, _ := SignArtifact(priv, offerC)
	ocPayload, _ := NewOfferPayload(SignedOffer{Offer: offerC, Sig: ocSig})

	offerS := offerA
	offerS.OfferID = "off-grade-s"
	offerS.Grade = "S"
	offerS.PricingMode = "subscription"
	offerS.SubscriptionSec = 7 * 86400
	offerS.FeedURL = "https://seller.example/v1/market/feeds/market-ops"
	osSig, _ := SignArtifact(priv, offerS)
	osPayload, _ := NewOfferPayload(SignedOffer{Offer: offerS, Sig: osSig})
	if err := ValidateMarketPayload(osPayload, "testnet", LaneOf("testnet", "ops"), now); err != nil {
		t.Fatalf("valid Grade S subscription offer rejected: %v", err)
	}

	ls := NewMarketLookupService(nil, nil)
	txA, _, err := BuildMarketCarrierTx(context.Background(), priv, oPayload, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	txC, _, err := BuildMarketCarrierTx(context.Background(), priv, ocPayload, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	txS, _, err := BuildMarketCarrierTx(context.Background(), priv, osPayload, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = script.OpFALSE
	tx1, _ := chainhash.NewHashFromHex("3000000000000000000000000000000000000000000000000000000000000001")
	tx2, _ := chainhash.NewHashFromHex("3000000000000000000000000000000000000000000000000000000000000002")
	tx3, _ := chainhash.NewHashFromHex("3000000000000000000000000000000000000000000000000000000000000003")
	_ = ls.OutputAdmittedByTopic(context.Background(), &module.OutputAdmittedByTopic{
		Outpoint: transaction.Outpoint{Txid: *tx1, Index: 0}, Topic: LaneOf("testnet", "ops"), LockingScript: txA.Outputs[0].LockingScript,
	})
	_ = ls.OutputAdmittedByTopic(context.Background(), &module.OutputAdmittedByTopic{
		Outpoint: transaction.Outpoint{Txid: *tx2, Index: 0}, Topic: LaneOf("testnet", "ops"), LockingScript: txC.Outputs[0].LockingScript,
	})
	_ = ls.OutputAdmittedByTopic(context.Background(), &module.OutputAdmittedByTopic{
		Outpoint: transaction.Outpoint{Txid: *tx3, Index: 0}, Topic: LaneOf("testnet", "ops"), LockingScript: txS.Outputs[0].LockingScript,
	})

	// Query spot offers with MinGrade=A and MaxSatsPer1kUnits=10000 -> only offerA matches.
	q, _ := json.Marshal(MarketQuery{
		Kind:              KindOffer,
		PricingMode:       "spot",
		MinGrade:          "A",
		UsageRights:       "distill_resellable",
		MaxSatsPer1kUnits: 10000,
	})
	ans, err := ls.Lookup(context.Background(), &lookup.LookupQuestion{Service: LookupService, Query: q})
	if err != nil {
		t.Fatalf("Lookup NMU offers: %v", err)
	}
	evs := ans.Result.([]MarketEvent)
	if len(evs) != 1 {
		t.Fatalf("expected 1 Grade A spot offer under 10000 milli-sats, got %d", len(evs))
	}

	qm, _ := json.Marshal(MarketQuery{Kind: KindOffer, MinGrade: "S", PricingMode: "subscription"})
	am, err := ls.Lookup(context.Background(), &lookup.LookupQuestion{Service: LookupService, Query: qm})
	if err != nil {
		t.Fatalf("Lookup subscription offer: %v", err)
	}
	if len(am.Result.([]MarketEvent)) != 1 {
		t.Fatalf("expected 1 subscription offer, got %d", len(am.Result.([]MarketEvent)))
	}
}
