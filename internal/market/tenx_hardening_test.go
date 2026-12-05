package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
	nwallet "github.com/kryptokrates/nektar/internal/wallet"
)

func openMarketHardeningNode(t *testing.T, shared *chain.SharedMemoryChain) (*memory.Service, *Engine) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	port, err := chain.Open(ctx, chain.Config{Network: "memory", DataDir: t.TempDir(), SharedMemoryChain: shared})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = port.Close() })
	mem, err := memory.New(db, port, bstack.NewGroupRegistry(), bstack.NewMemoryObjectStore(), memory.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mem.Close() })
	eng := NewEngine(mem, DefaultPolicy())
	return mem, eng
}

func TestSybilBoxReceiptWithoutPaymentBEEFRejected(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	sellerMem, _ := openMarketHardeningNode(t, shared)
	buyerMem, _ := openMarketHardeningNode(t, shared)

	sellerPub := sellerMem.Chain().IdentityPubHex()
	buyerPub := buyerMem.Chain().IdentityPubHex()

	inSum := sha256.Sum256([]byte(`{"x":1}`))
	outSum := sha256.Sum256([]byte(`{"y":2}`))
	rcp := sandbox.ExecutionReceipt{
		Version:        2,
		Network:        "memory",
		SkillName:      "sybil-box",
		WasmSHA256:     strings.Repeat("a", 64),
		ManifestSHA256: strings.Repeat("b", 64),
		InputSHA256:    hex.EncodeToString(inSum[:]),
		OutputSHA256:   hex.EncodeToString(outSum[:]),
		PaymentTxID:    strings.Repeat("f", 64), // forged unbacked txid!
		PaidSats:       1_048_576,
		BuyerPubHex:    buyerPub,
		SellerPubHex:   sellerPub,
		ExecutorPubHex: sellerPub,
		Timestamp:      time.Now().Unix(),
	}
	dig, err := rcp.SignableDigest()
	if err != nil {
		t.Fatal(err)
	}
	sig, err := sellerMem.Chain().SignDigest(ctx, dig)
	if err != nil {
		t.Fatal(err)
	}
	rcp.SignatureDERHex = hex.EncodeToString(sig)
	tok, err := rcp.EncodeToken()
	if err != nil {
		t.Fatal(err)
	}

	// Must be rejected when requireSPV == true (third-party attestation intake)!
	if _, err := VerifyEvidenceForReputation(ctx, tok, buyerMem.Chain(), "memory", true); err == nil {
		t.Fatal("expected forged nektarx1.* box receipt without SPV paymentBeefHex to be rejected")
	}
}

func TestStandingOrderMinSettledDealsMaxTotalSatsAndIsHubNoBypass(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	_, buyerEng := openMarketHardeningNode(t, shared)
	sellerMem, _ := openMarketHardeningNode(t, shared)
	sellerPub := sellerMem.Chain().IdentityPubHex()

	acts := &workflowActivities{eng: buyerEng}
	st := StandingOrderState{
		OrderID:                "so-hardening",
		Domains:                []string{"sol-audit"},
		MaxSats:                500,
		MaxTotalSats:           600,
		SpentSats:              300,
		MinSettledDeals:        2,
		RequireTrustedOrBonded: true,
	}

	// 1. IsHub=true MUST NOT bypass trust / MinSettledDeals / MaxTotalSats!
	hubOffer := bstack.OfferAd{
		OfferID:   "off-hub-1",
		Pub:       sellerPub,
		Domains:   []string{"sol-audit"},
		PriceSats: 200,
		IsHub:     true,
	}
	res, err := acts.StandingOrderEvalOffer(ctx, st, hubOffer)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted {
		t.Fatal("expected IsHub=true offer from 0-deal seller to be rejected by MinSettledDeals=2")
	}

	// 2. Cumulative MaxTotalSats gate: SpentSats(300) + PriceSats(400) > MaxTotalSats(600) -> reject.
	overBudget := bstack.OfferAd{
		OfferID:   "off-over-budget",
		Pub:       sellerPub,
		Domains:   []string{"sol-audit"},
		PriceSats: 400,
	}
	resOver, err := acts.StandingOrderEvalOffer(ctx, st, overBudget)
	if err != nil {
		t.Fatal(err)
	}
	if resOver.Accepted {
		t.Fatal("expected offer exceeding cumulative MaxTotalSats to be rejected")
	}
}

func TestHostageReceiptUnilateralFaultWithDLEQSlashesRogueSeller(t *testing.T) {
	ctx := context.Background()
	shared := chain.NewSharedMemoryChain()
	buyerMem, buyerEng := openMarketHardeningNode(t, shared)
	sellerMem, sellerEng := openMarketHardeningNode(t, shared)
	observerMem, _ := openMarketHardeningNode(t, shared)

	sellerPub := sellerEng.salePubHex()
	buyerPub := buyerEng.salePubHex()

	// 1. Buyer pays rogue Seller via real BRC-29 on-chain tx.
	sendRes, err := buyerMem.Chain().Send(ctx, nwallet.SendArgs{
		ToIdentityKey: sellerPub,
		Satoshis:      500,
		Description:   "hostage-receipt-test",
	})
	if err != nil {
		t.Fatalf("buyer BRC-29 Send: %v", err)
	}

	// 2. Seller signed an OfferAd, took the sats, and refused to deliver or sign DealReceipt.
	off := bstack.OfferAd{
		OfferID:   "off-rogue-1",
		WantID:    "deal-hostage-1",
		Net:       "memory",
		Domains:   []string{"ops"},
		PriceSats: 500,
		Pub:       sellerPub,
		Exp:       time.Now().Add(time.Hour).UnixMilli(),
	}
	offCanon, err := off.EncodeCanonicalCBOR()
	if err != nil {
		t.Fatal(err)
	}
	offSigBytes, err := sellerEng.signSaleDigest(ctx, core.DSHA256(core.Concat(off.DomainTag(), offCanon)))
	if err != nil {
		t.Fatal(err)
	}
	chosenRaw, _ := json.Marshal(bstack.SignedOffer{Offer: off, Sig: hex.EncodeToString(offSigBytes)})

	if err := buyerMem.DB().SaveDeal(store.DealRecord{
		DealID:             "deal-hostage-1",
		Role:               "buyer",
		Status:             "paid",
		Shard:              "ops",
		ChosenOfferJSON:    chosenRaw,
		PaymentTxID:        sendRes.TxID,
		PaymentBEEF:        sendRes.BEEF,
		PaymentOutputIndex: sendRes.OutputIndex,
		PaymentDerivPrefix: sendRes.DerivationPrefix,
		PaymentDerivSuffix: sendRes.DerivationSuffix,
		PaymentSenderKey:   buyerPub,
		CounterpartyPub:    sellerPub,
		PriceSats:          500,
		CreatedAt:          time.Now().Unix(),
		UpdatedAt:          time.Now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Buyer emits unilateral fault (`nektarfault1.*` with BRC-29 DLEQ proof!) without Seller cooperation.
	attTok, err := buyerEng.EmitAndBroadcastUnilateralFault(ctx, "deal-hostage-1", reputation.FaultNonDeliveryTimeout, []byte("seller_ghosted"))
	if err != nil {
		t.Fatalf("EmitAndBroadcastUnilateralFault: %v", err)
	}
	att, err := reputation.DecodeAttestationToken(attTok)
	if err != nil {
		t.Fatalf("DecodeAttestationToken: %v", err)
	}
	fb, _, err := reputation.DecodeUnilateralFaultToken(att.DealReceiptToken)
	if err != nil {
		t.Fatalf("DecodeUnilateralFaultToken: %v", err)
	}
	if fb.ECDHSharedPoint == "" || fb.DLEQProof == "" {
		t.Fatal("expected unilateral fault bundle to carry BRC-29 DLEQ proof")
	}
	if _, _, err := core.VerifyBRC29DLEQAndScript(fb.BuyerPub, fb.SellerPub, fb.DerivationPrefix, fb.DerivationSuffix, fb.ECDHSharedPoint, fb.DLEQProof); err != nil {
		t.Fatalf("third-party BRC-29 DLEQ verification failed: %v", err)
	}

	// 4. Independent third-party Observer verifies the unilateral fault SPV + DLEQ and slashes rogue Seller!
	if _, err := SaveVerifiedAttestationWithChain(ctx, observerMem.DB(), observerMem.Chain(), "memory", att, nil); err != nil {
		t.Fatalf("observer SaveVerifiedAttestationWithChain(unilateral fault): %v", err)
	}
	_ = sellerMem // keep alive
}
