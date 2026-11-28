package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/store"
)

// Test-only helpers relocated out of production files so the production binary
// only compiles the live 6D ranking and broker/workflow trade paths.

func RankOffersWithRepAndBonds(want bstack.WantAd, offers []bstack.OfferAd, pol *Policy, reps map[string]store.SellerReputation, verifiedBondSats map[string]uint64) []ScoredOffer {
	return RankOffersWith6DReputation(want, offers, pol, reps, nil, verifiedBondSats)
}

func ExecuteAtomicKnowledgeTrade(
	ctx context.Context,
	buyer *Engine,
	seller *Engine,
	sellerShard string,
	sellerSeq int64,
	buyerShard string,
	priceSats uint64,
) (*DealState, error) {
	if err := buyer.policy.CanSpend(seller.mem.Chain().IdentityPubHex(), priceSats); err != nil { //nolint:contextcheck // external non-ctx dependency
		return nil, err
	}
	buyerPub := buyer.mem.Chain().IdentityPubHex()

	recalledSeller, _ := seller.mem.Recall(ctx, memory.RecallInput{Shard: sellerShard})
	var sellerLeaf string
	for _, rf := range recalledSeller {
		if rf.Seq == sellerSeq {
			sellerLeaf = rf.Leaf
			break
		}
	}
	saleOffer, revealKey, chirpURL, err := seller.PrepareDirectSale(ctx, sellerShard, sellerSeq, priceSats, buyerPub)
	if err != nil {
		return nil, err
	}
	if err := contracts.VerifySaleOffer(saleOffer, buyerPub, sellerLeaf); err != nil {
		return nil, fmt.Errorf("market: buyer rejected invalid offer: %w", err)
	}
	sellerPayScript, err := seller.mem.Chain().Signer().FundScript()
	if err != nil {
		return nil, err
	}
	payTx, fee, spend, err := buyer.mem.Chain().BuildFundedTx(ctx, []*transaction.TransactionOutput{
		{Satoshis: priceSats, LockingScript: sellerPayScript},
	})
	if err != nil {
		return nil, fmt.Errorf("market: buyer fund payment: %w", err)
	}
	payTxID, err := buyer.mem.Chain().Broadcast(ctx, payTx, fee, spend)
	if err != nil {
		return nil, fmt.Errorf("market: buyer broadcast payment: %w", err)
	}
	ctBytes, err := bstack.ResolveChirp(seller.mem.Objects(), chirpURL)
	if err != nil {
		return nil, fmt.Errorf("market: buyer fetch CHIRP ciphertext: %w", err)
	}
	saleOffer.CiphertextHex = hex.EncodeToString(ctBytes)
	plaintext, err := contracts.ClaimKeyedSale(saleOffer, revealKey[:])
	if err != nil {
		return nil, fmt.Errorf("market: buyer BRC-369 claim failed: %w", err)
	}
	deliveredTxt := string(plaintext)
	if memrepo.IsCapsuleBytes(plaintext) {
		decCap, rep, vErr := memrepo.VerifyCapsuleStream(ctx, bytes.NewReader(plaintext), memrepo.CapsuleVerifyOpts{
			Objects:    buyer.mem.Objects(),
			Tracker:    buyer.mem.Chain().Tracker(),
			MemoryMode: buyer.mem.Chain().Network() == "memory",
		})
		if vErr != nil || rep == nil || !rep.OK {
			reason := ""
			if rep != nil {
				reason = rep.Reason
			}
			return nil, fmt.Errorf("market: buyer .nkt capsule verification failed: %w %s", vErr, reason)
		}
		if _, iErr := buyer.mem.ImportCapsuleStream(ctx, bytes.NewReader(plaintext), buyerShard, memrepo.DefaultBranch, true, nil, nil); iErr != nil {
			return nil, fmt.Errorf("market: buyer import .nkt capsule: %w", iErr)
		}
		if len(decCap.Fragments) > 0 {
			deliveredTxt = string(decCap.Fragments[0].Data)
		}
	} else {
		if _, err := buyer.mem.Remember(ctx, memory.RememberInput{
			Shard:   buyerShard,
			Text:    deliveredTxt,
			Source:  "market:" + shortPub(seller.mem.Chain().IdentityPubHex()),
			Tainted: true,
		}); err != nil {
			return nil, err
		}
	}
	if _, err := buyer.mem.AnchorShard(ctx, buyerShard); err != nil {
		return nil, err
	}
	buyer.policy.RecordSpend(priceSats) //nolint:contextcheck // external non-ctx dependency
	dealID := saleOffer.KeyCommitment
	if len(dealID) > 16 {
		dealID = dealID[:16]
	}
	return &DealState{
		DealID:       "direct-" + dealID,
		Role:         "buyer",
		Status:       "settled",
		SaleOffer:    saleOffer,
		ChirpURL:     chirpURL,
		PaymentTxID:  payTxID,
		Shard:        buyerShard,
		DeliveredTxt: deliveredTxt,
		UpdatedAt:    time.Now().Unix(),
	}, nil
}
