package bstack

import (
	"context"
	"encoding/hex"
	"fmt"
	"testing"
	"time"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/lightwebinc/bcommon/module"
)

func TestSellerQualityStatsFiltersSelfDealsAndCountsRepeatBuyers(t *testing.T) {
	ctx := context.Background()
	factory := NewMarketModuleWithLanes("regtest", nil, nil)
	mod, err := factory(nil)
	if err != nil {
		t.Fatalf("NewMarketModuleWithLanes: %v", err)
	}
	ls := mod.Lookups[LookupService].(*MarketLookupService)
	lane := LaneOf("regtest", "ops")

	sellerKey, _ := ec.NewPrivateKey()
	sellerPub := hex.EncodeToString(sellerKey.PubKey().Compressed())
	buyer1Key, _ := ec.NewPrivateKey()
	buyer1Pub := hex.EncodeToString(buyer1Key.PubKey().Compressed())
	buyer2Key, _ := ec.NewPrivateKey()
	buyer2Pub := hex.EncodeToString(buyer2Key.PubKey().Compressed())

	admitAtt := func(signer *ec.PrivateKey, signerPub, dealID, rcpHash string, compBP int64) {
		t.Helper()
		att := AttestationAd{
			AttestHash:      fmt.Sprintf("%064x", len(dealID)*1000+int(compBP)),
			Role:            "buyer_rates_seller",
			Pub:             signerPub,
			SubjectPub:      sellerPub,
			Net:             "regtest",
			Domains:         []string{"ops"},
			DealID:          dealID,
			DealReceiptHash: rcpHash,
			Token:           "nektarrep1." + dealID,
			CompositeBP:     compBP,
			Exp:             time.Now().Add(time.Hour).UnixMilli(),
		}
		sig, sErr := SignArtifact(signer, att)
		if sErr != nil {
			t.Fatal(sErr)
		}
		p, pErr := NewAttestationPayload(SignedAttestation{Attestation: att, Sig: sig})
		if pErr != nil {
			t.Fatal(pErr)
		}
		tx, raw, bErr := BuildMarketCarrierTx(ctx, signer, p, nil, 0)
		if bErr != nil {
			t.Fatal(bErr)
		}
		beef, _, cErr := ParseCarrierBEEF(raw)
		if cErr != nil {
			t.Fatal(cErr)
		}
		inst, iErr := mod.Topics[lane].IdentifyAdmissibleOutputs(ctx, beef, tx.TxID(), nil)
		if iErr != nil || len(inst.OutputsToAdmit) != 1 {
			t.Fatalf("admit attestation %s: inst=%+v err=%v", dealID, inst, iErr)
		}
		vout := inst.OutputsToAdmit[0]
		if err := ls.OutputAdmittedByTopic(ctx, &module.OutputAdmittedByTopic{
			Mode:          module.AdmitLockingScript,
			Outpoint:      transaction.Outpoint{Txid: *tx.TxID(), Index: vout},
			Topic:         lane,
			LockingScript: tx.Outputs[vout].LockingScript,
			AtomicBEEF:    raw,
		}); err != nil {
			t.Fatalf("ls admit %s: %v", dealID, err)
		}
	}

	// Self-sybil attestation MUST be ignored!
	admitAtt(sellerKey, sellerPub, "deal-self-1", "1111111111111111111111111111111111111111111111111111111111111111", 9900)
	// Two real sales from buyer1 (making buyer1 a repeat buyer!) + 1 sale from buyer2 + 1 slash from buyer2.
	admitAtt(buyer1Key, buyer1Pub, "deal-b1-1", "2222222222222222222222222222222222222222222222222222222222222222", 9000)
	admitAtt(buyer1Key, buyer1Pub, "deal-b1-2", "3333333333333333333333333333333333333333333333333333333333333333", 9200)
	admitAtt(buyer2Key, buyer2Pub, "deal-b2-1", "4444444444444444444444444444444444444444444444444444444444444444", 8800)
	admitAtt(buyer2Key, buyer2Pub, "deal-b2-slash", "5555555555555555555555555555555555555555555555555555555555555555", 2000)

	st := ls.SellerQualityStats(sellerPub)
	if st.VerifiedSales != 3 || st.UniqueBuyers != 2 || st.RepeatBuyers != 1 || st.VerifiedSlashes != 1 {
		t.Fatalf("unexpected SellerQualityStats: %+v", st)
	}
}
