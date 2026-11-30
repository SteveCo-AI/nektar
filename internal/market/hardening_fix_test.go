package market

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lightwebinc/bbox/boxrec"
	"github.com/lightwebinc/bbox/reader"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/store"
)

func TestBilateralDealReceiptSaleKeyMatchAndMismatchRejected(t *testing.T) {
	ctx := context.Background()
	_, buyerEng, buyerBroker := newTestNodeForEscrow(t, nil)
	_, sellerEng, sellerBroker := newTestNodeForEscrow(t, nil)

	dr := DealReceipt{
		Version:       1,
		DealID:        "want-bilat-1",
		OfferID:       "off-bilat-1",
		BuyerPub:      buyerBroker.PubHex(),
		SellerPub:     sellerBroker.PubHex(),
		PriceSats:     200,
		PaymentTxID:   strings.Repeat("aa", 32),
		KeyCommitment: strings.Repeat("bb", 32),
		FragmentLeaf:  strings.Repeat("cc", 32),
		SettledAt:     time.Now().Unix(),
	}
	if err := SignDealReceiptSeller(ctx, sellerEng.salePubHex(), sellerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptSeller: %v", err)
	}
	// Attempting to countersign with a DIFFERENT buyerPub MUST fail closed without mutating BuyerPub!
	otherPub := sellerEng.salePubHex()
	if err := SignDealReceiptBuyer(ctx, otherPub, sellerEng.signSaleDigest, &dr); err == nil {
		t.Fatal("expected SignDealReceiptBuyer to reject mismatched buyerPub on seller-signed receipt")
	}
	if dr.BuyerPub != buyerBroker.PubHex() {
		t.Fatalf("expected BuyerPub preserved after rejected countersign, got %s", dr.BuyerPub)
	}
	// Countersigning with matching buyer saleKey succeeds and preserves SellerSig!
	if err := SignDealReceiptBuyer(ctx, buyerEng.salePubHex(), buyerEng.signSaleDigest, &dr); err != nil {
		t.Fatalf("SignDealReceiptBuyer: %v", err)
	}
	vr := VerifyDealReceipt(dr, true)
	if !vr.OK || !vr.Bilateral || !vr.SellerVerified || !vr.BuyerVerified {
		t.Fatalf("expected valid bilateral DealReceipt, got %+v", vr)
	}
}

func TestStandingOrderInboxPreservesControlEvents(t *testing.T) {
	ctx := context.Background()
	_, eng, _ := newTestNodeForEscrow(t, nil)
	wc, err := eng.StartWorkflows(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("StartWorkflows: %v", err)
	}
	defer func() { _ = eng.CloseWorkflows() }()

	orderID := "so-preserve-ctrl-1"
	if _, err := wc.StartStandingOrderAsync(ctx, orderID, StandingOrderInput{
		OrderID: orderID,
		Domains: []string{"ops"},
		MaxSats: 100,
		TTL:     time.Hour,
	}); err != nil {
		t.Fatalf("StartStandingOrderAsync: %v", err)
	}
	for i := range 70 {
		_, _ = wc.SignalStandingOrderOffer(ctx, orderID, bstack.OfferAd{
			OfferID:   "off-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i/26)),
			Domains:   []string{"ops"},
			PriceSats: 9999,
		})
	}
	if ok, err := wc.CancelStandingOrder(ctx, orderID, "operator cancel"); err != nil || !ok {
		t.Fatalf("CancelStandingOrder: ok=%v err=%v", ok, err)
	}
	var cancelled bool
	for range 80 {
		if st, gErr := wc.StandingOrderStatus(ctx, orderID); gErr == nil && st.Status == "cancelled" {
			cancelled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !cancelled {
		st, _ := wc.StandingOrderStatus(ctx, orderID)
		t.Fatalf("expected cancel control signal preserved under 70-offer flood, got %+v", st)
	}
}

func TestBboxItemRejectsMismatchedRecipientAndExpired(t *testing.T) {
	ctx := context.Background()
	_, _, buyerBroker := newTestNodeForEscrow(t, nil)
	_, _, sellerBroker := newTestNodeForEscrow(t, nil)
	_, _, otherBroker := newTestNodeForEscrow(t, nil)

	offerID := "off-aud-1"
	dealID := "want-aud-1"
	replyCh := make(chan PurchaseResponse, 2)
	buyerBroker.mu.Lock()
	buyerBroker.bboxReplies[offerID] = replyCh
	buyerBroker.registerBboxExpectationLocked(offerID, sellerBroker.PubHex(), dealID, time.Now().Unix())
	buyerBroker.mu.Unlock()

	bodyRaw, _ := json.Marshal(PurchaseResponse{
		OK:            true,
		Status:        "settled",
		OfferID:       offerID,
		SellerPub:     sellerBroker.PubHex(),
		ContentKeyHex: strings.Repeat("22", 32),
	})
	innerRaw, _ := json.Marshal(bboxInnerPayload{
		DealID:  dealID,
		Nonce:   "aud-nonce-1",
		Payload: json.RawMessage(bodyRaw),
	})
	sellerPW, err := sellerBroker.engine.signer.ProtoWallet()
	if err != nil {
		t.Fatalf("ProtoWallet: %v", err)
	}
	normOffice := bstack.NormalizeBboxOffice("nektar")
	now := uint64(time.Now().Unix())

	// 1. Envelope addressed to a DIFFERENT recipient (otherBroker) MUST be rejected by buyerBroker.
	aadOther := bstack.BboxAAD(normOffice, sellerBroker.PubHex(), otherBroker.PubHex(), "", "reveal_key")
	_, envOtherCBOR, err := bstack.SealNativeBboxEnvelope(ctx, sellerPW, normOffice, "reveal_key", sellerBroker.PubHex(), otherBroker.PubHex(), aadOther, innerRaw, now, now+3600)
	if err != nil {
		t.Fatalf("SealNativeBboxEnvelope(other): %v", err)
	}
	beefOther, err := sellerBroker.mintBboxCarrierBEEF(ctx, sellerPW, envOtherCBOR)
	if err != nil {
		t.Fatalf("mintBboxCarrierBEEF(other): %v", err)
	}
	otherPub, _ := otherBroker.myPubBytes()
	itemOther, err := reader.Verify(ctx, beefOther, normOffice, boxrec.TxEnvelope, otherPub, sellerBroker.bboxChainTracker())
	if err != nil {
		t.Fatalf("reader.Verify(other): %v", err)
	}
	if err := buyerBroker.handleBboxItem(ctx, "https://hub-b.example", itemOther); err != nil {
		t.Fatalf("handleBboxItem(other): %v", err)
	}
	if len(replyCh) != 0 {
		t.Fatalf("expected mismatched recipient bbox item to be rejected, got %d replies", len(replyCh))
	}

	// 2. Expired envelope addressed to buyerBroker MUST also be rejected!
	aadBuyer := bstack.BboxAAD(normOffice, sellerBroker.PubHex(), buyerBroker.PubHex(), "", "reveal_key")
	_, envExpCBOR, err := bstack.SealNativeBboxEnvelope(ctx, sellerPW, normOffice, "reveal_key", sellerBroker.PubHex(), buyerBroker.PubHex(), aadBuyer, innerRaw, now-200, now-10)
	if err != nil {
		t.Fatalf("SealNativeBboxEnvelope(expired): %v", err)
	}
	beefExp, err := sellerBroker.mintBboxCarrierBEEF(ctx, sellerPW, envExpCBOR)
	if err != nil {
		t.Fatalf("mintBboxCarrierBEEF(expired): %v", err)
	}
	buyerPub, _ := buyerBroker.myPubBytes()
	itemExp, err := reader.Verify(ctx, beefExp, normOffice, boxrec.TxEnvelope, buyerPub, sellerBroker.bboxChainTracker())
	if err != nil {
		t.Fatalf("reader.Verify(expired): %v", err)
	}
	if err := buyerBroker.handleBboxItem(ctx, "https://hub-b.example", itemExp); err != nil {
		t.Fatalf("handleBboxItem(expired): %v", err)
	}
	if len(replyCh) != 0 {
		t.Fatalf("expected expired bbox item to be rejected, got %d replies", len(replyCh))
	}
}

func TestClearPendingPaymentAndOfferMatch(t *testing.T) {
	mem, eng, _ := newTestNodeForEscrow(t, nil)
	offJSON, _ := json.Marshal(bstack.OfferAd{OfferID: "off-seller-1", Pub: "seller-1"})
	if err := eng.persistDealRecordChecked(store.DealRecord{
		DealID:          "deal-failover-1",
		Role:            "buyer",
		Status:          "payment_pending",
		ChosenOfferJSON: offJSON,
		CounterpartyPub: "seller-1",
		PaymentTxID:     "tx-aborted-1",
		PaymentBEEF:     []byte{0x01, 0x02},
	}); err != nil {
		t.Fatalf("persistDealRecordChecked: %v", err)
	}
	rec, err := mem.DB().GetDeal("deal-failover-1")
	if err != nil {
		t.Fatalf("GetDeal: %v", err)
	}
	if !offerMatchesDealRecord(rec, "off-seller-1") {
		t.Fatal("expected matching OfferID to pass offerMatchesDealRecord")
	}
	if offerMatchesDealRecord(rec, "off-seller-2") {
		t.Fatal("expected different OfferID to fail offerMatchesDealRecord")
	}
	eng.clearPendingPayment("deal-failover-1")
	after, err := mem.DB().GetDeal("deal-failover-1")
	if err != nil {
		t.Fatalf("GetDeal after clear: %v", err)
	}
	if after.PaymentTxID != "" || len(after.PaymentBEEF) != 0 {
		t.Fatalf("expected pending payment cleared, got txid=%q beefLen=%d", after.PaymentTxID, len(after.PaymentBEEF))
	}
}
