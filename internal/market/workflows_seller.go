package market

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

type sellerPrepResult struct {
	Offer       contracts.KeyedSaleOffer `json:"offer"`
	ChirpURL    string                   `json:"chirpUrl"`
	ZeroConfMax uint64                   `json:"zeroConfMax"`
	NowUnix     int64                    `json:"nowUnix"`
	FailedErr   string                   `json:"failedErr,omitempty"`
}

func awaitSellerSignal(ctx context.Context, ch <-chan PaymentSignal, timeout time.Duration) (PaymentSignal, bool) {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return PaymentSignal{}, false
	case sig, ok := <-ch:
		return sig, ok
	case <-timer.C:
		return PaymentSignal{}, false
	}
}

func (e *Engine) runSellerDeal(
	ctx context.Context,
	offerID string,
	dealID string,
	in SellerDealInput,
	prep sellerPrepResult,
	payCh <-chan PaymentSignal,
	confCh <-chan PaymentSignal,
) (DealState, error) {
	acts := &workflowActivities{eng: e}
	st := DealState{
		DealID:    offerID,
		Role:      "seller",
		Status:    "offered",
		Want:      in.Want,
		SaleOffer: &prep.Offer,
		ChirpURL:  prep.ChirpURL,
		Shard:     in.Shard,
		UpdatedAt: prep.NowUnix,
	}

	ttl := in.OfferTTL
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	paySig, gotPay := awaitSellerSignal(ctx, payCh, ttl)
	if !gotPay {
		if e.mem != nil && e.mem.DB() != nil {
			if existing, err := e.mem.DB().GetDeal(dealID); err == nil && existing.Status == "settled" {
				return dealStateFromRecord(existing), nil
			}
		}
		if ctx.Err() != nil {
			return st, ctx.Err()
		}
		expNow, pErr := acts.PersistDealState(ctx, store.DealRecord{
			DealID: dealID,
			Role:   "seller",
			Status: "expired",
			Error:  "offer expired waiting for buyer payment",
		})
		if pErr != nil {
			log.Printf("market: persist expired seller deal %s: %v", dealID, pErr)
		}
		st.UpdatedAt = expNow
		st.Status = "expired"
		st.Error = "offer expired waiting for buyer payment"
		return st, nil
	}

	if !paySig.Confirmed && (prep.ZeroConfMax == 0 || paySig.AmountSats > prep.ZeroConfMax) {
		pendNow, pErr := acts.PersistDealState(ctx, store.DealRecord{
			DealID:      dealID,
			Role:        "seller",
			Status:      "payment_pending",
			PaymentTxID: paySig.TxID,
		})
		if pErr != nil {
			log.Printf("market: persist payment_pending seller deal %s: %v", dealID, pErr)
		}
		st.UpdatedAt = pendNow
		st.Status = "payment_pending"
		st.PaymentTxID = paySig.TxID

		confTimeout := in.ConfirmTimeout
		if confTimeout <= 0 {
			confTimeout = 2 * time.Hour
		}
		confSig, gotConf := awaitSellerSignal(ctx, confCh, confTimeout)
		if !gotConf {
			if e.mem != nil && e.mem.DB() != nil {
				if existing, err := e.mem.DB().GetDeal(dealID); err == nil && existing.Status == "settled" {
					return dealStateFromRecord(existing), nil
				}
			}
			if ctx.Err() != nil {
				return st, ctx.Err()
			}
			expNow, eErr := acts.PersistDealState(ctx, store.DealRecord{
				DealID:      dealID,
				Role:        "seller",
				Status:      "expired",
				PaymentTxID: paySig.TxID,
				Error:       "timed out waiting for payment confirmation",
			})
			if eErr != nil {
				log.Printf("market: persist confirmation-timeout seller deal %s: %v", dealID, eErr)
			}
			st.UpdatedAt = expNow
			st.Status = "expired"
			st.Error = "timed out waiting for payment confirmation"
			return st, nil
		}
		paySig = confSig
	}

	settleNow, sErr := acts.SellerSettle(ctx, offerID, dealID, in, paySig)
	if sErr != nil {
		return st, sErr
	}
	st.PaymentTxID = paySig.TxID
	st.Status = "settled"
	st.UpdatedAt = settleNow
	return st, nil
}

func (a *workflowActivities) SellerPrepareSale(ctx context.Context, offerID, dealID string, in SellerDealInput) (sellerPrepResult, error) {
	e := a.eng
	now := time.Now().Unix()
	if e.policy != nil {
		if err := e.policy.Refresh(); err != nil { //nolint:contextcheck // external non-ctx dependency
			return sellerPrepResult{}, err
		}
	}
	_, _, _, zeroConfMax, _, _, _ := e.policy.Snapshot() //nolint:contextcheck // external non-ctx dependency

	mat, prepErr := e.prepareSellerOfferMaterial(ctx, dealID, in)
	if prepErr != nil {
		return sellerPrepResult{}, prepErr
	}
	offer, revealKeyHex, chirpURL, pb := mat.offer, mat.revealKeyHex, mat.chirpURL, mat.pb

	sealSellerKey := func() (string, error) {
		if br := e.getBroker(); br != nil {
			return br.sealKeyAtRest(ctx, revealKeyHex)
		}
		return e.sealKeyAtRest(ctx, revealKeyHex)
	}
	sealedReveal, sealErr := sealSellerKey()
	if sealErr != nil {
		return sellerPrepResult{}, sealErr
	}
	alreadySettled := false
	if e.mem != nil && e.mem.DB() != nil {
		if existingDeal, gErr := e.mem.DB().GetDeal(dealID); gErr == nil && existingDeal.Status == "settled" { //nolint:contextcheck // external non-ctx dependency
			alreadySettled = true
		}
		saleJSON, _ := json.Marshal(offer)
		var pbJSON []byte
		if pb != nil {
			pbJSON, _ = json.Marshal(pb)
		}
		if err := e.mem.DB().SavePendingSale(store.PendingSaleRecord{ //nolint:contextcheck // external non-ctx dependency
			OfferID:         offerID,
			WantID:          in.Want.WantID,
			BuyerPub:        in.BuyerPub,
			Shard:           in.Shard,
			Seq:             in.Seq,
			SaleOfferJSON:   saleJSON,
			RevealKeyHex:    sealedReveal,
			ChirpURL:        chirpURL,
			ProofBundleJSON: pbJSON,
			ExpiresAt:       int64(offer.ExpiresAt),
			Settled:         alreadySettled,
		}); err != nil {
			return sellerPrepResult{}, err
		}
	}
	wantJSON, _ := json.Marshal(in.Want)
	if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:          dealID,
		Role:            "seller",
		Status:          "offered",
		Shard:           in.Shard,
		WantJSON:        wantJSON,
		ClaimKeyHex:     sealedReveal,
		ChirpURL:        chirpURL,
		CounterpartyPub: in.BuyerPub,
		PriceSats:       in.PriceSats,
	}); err != nil {
		return sellerPrepResult{}, err
	}
	return sellerPrepResult{
		Offer:       *offer,
		ChirpURL:    chirpURL,
		ZeroConfMax: zeroConfMax,
		NowUnix:     now,
	}, nil
}

type sellerOfferMaterial struct {
	offer        *contracts.KeyedSaleOffer
	revealKeyHex string
	chirpURL     string
	pb           *contracts.ProofBundle
}

func (e *Engine) prepareSellerOfferMaterial(ctx context.Context, dealID string, in SellerDealInput) (sellerOfferMaterial, error) {
	if in.PreCreatedOffer != nil && in.RevealKeyHex != "" {
		return sellerOfferMaterial{
			offer:        in.PreCreatedOffer,
			revealKeyHex: in.RevealKeyHex,
			chirpURL:     in.ChirpURL,
			pb:           in.ProofBundle,
		}, nil
	}
	offer, rk, chirpURL, pErr := e.PrepareDirectSale(ctx, in.Shard, in.Seq, in.PriceSats, in.BuyerPub)
	if pErr != nil {
		if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID: dealID,
			Role:   "seller",
			Status: "failed",
			Shard:  in.Shard,
			Error:  pErr.Error(),
		}); err != nil {
			log.Printf("market: persist failed seller prep deal %s: %v", dealID, err)
		}
		return sellerOfferMaterial{}, pErr
	}
	var pb *contracts.ProofBundle
	if pBundle, _, _ := e.mem.Prove(ctx, in.Shard, in.Seq); pBundle != nil {
		pb = pBundle
	}
	return sellerOfferMaterial{
		offer:        offer,
		revealKeyHex: hex.EncodeToString(rk[:]),
		chirpURL:     chirpURL,
		pb:           pb,
	}, nil
}

func (a *workflowActivities) SellerSettle(ctx context.Context, offerID, dealID string, in SellerDealInput, paySig PaymentSignal) (int64, error) {
	e := a.eng
	now := time.Now().Unix()
	if e.mem != nil && e.mem.DB() != nil {
		if err := e.mem.DB().MarkPendingSaleSettled(offerID); err != nil { //nolint:contextcheck // external non-ctx dependency
			return 0, err
		}
		if err := e.mem.DB().RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // external non-ctx dependency
			Kind:       "deal_sell",
			SatsDelta:  int64(in.PriceSats),
			OntologyID: reputation.NormalizeOntologyID(in.Want.OntologyID),
			Shard:      in.Shard,
			DealID:     dealID,
			CreatedAt:  now,
		}); err != nil {
			log.Printf("market: record seller economics event %s: %v", dealID, err)
		}
		e.updateSellerDynamicPricingOnSale(in.Shard, in.Want.OntologyID, now) //nolint:contextcheck // external non-ctx dependency
		e.emitSellerPostDealAttestation(ctx, dealID, in.Want)
	}
	if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
		DealID:      dealID,
		Role:        "seller",
		Status:      "settled",
		PaymentTxID: paySig.TxID,
		Error:       "",
	}); err != nil {
		return 0, err
	}
	return now, nil
}

func (e *Engine) updateSellerDynamicPricingOnSale(shard, ontologyID string, now int64) {
	listings, lErr := e.mem.DB().ListSellListings()
	if lErr != nil {
		return
	}
	for _, l := range listings {
		if l.Shard != shard || len(l.DynamicPricingJSON) == 0 {
			continue
		}
		dp := ParseDynamicPriceState(l.DynamicPricingJSON, l.PriceSats)
		var sellerComp int64 = 7500
		if r6, rErr := e.mem.DB().GetReputation6D(e.salePubHex(), reputation.NormalizeOntologyID(ontologyID)); rErr == nil && r6.CompositeBP > 0 {
			sellerComp = r6.CompositeBP
		}
		nextPrice := dp.OnDemandHit(l.PriceSats, sellerComp, now)
		if rawDyn, mErr := json.Marshal(dp); mErr == nil {
			if err := e.mem.DB().UpdateSellListingPricing(l.Shard, nextPrice, rawDyn); err != nil {
				log.Printf("market: update sell listing pricing %s: %v", l.Shard, err)
			}
		}
		return
	}
}

func (e *Engine) emitSellerPostDealAttestation(ctx context.Context, dealID string, want bstack.WantAd) {
	dRec, gErr := e.mem.DB().GetDeal(dealID) //nolint:contextcheck // external non-ctx dependency
	if gErr != nil || len(dRec.DealReceiptJSON) == 0 {
		return
	}
	var dr DealReceipt
	if json.Unmarshal(dRec.DealReceiptJSON, &dr) != nil || dr.DealID == "" || dr.BuyerPub == "" {
		return
	}
	// Wait for HandleDealCountersig when BuyerSig has not arrived yet so we never emit invalid unilateral deal receipts.
	if dr.BuyerSig == "" {
		return
	}
	if len(dr.PaymentBEEF) == 0 && len(dRec.PaymentBEEF) > 0 {
		dr.PaymentBEEF = dRec.PaymentBEEF
	}
	bScores := reputation.EvaluateBuyerCollaboration(reputation.SellerEvalInput{
		BuyerPub:          dr.BuyerPub,
		OntologyID:        want.OntologyID,
		HasPinnedOntology: want.OntologyID != "",
		CleanFirstPay:     true,
	})
	if _, err := e.EmitPostDealAttestation(ctx, reputation.RoleSellerRatesBuyer, dr, want.OntologyID, bScores, want.Domains); err != nil {
		log.Printf("market: emit seller post-deal attestation %s: %v", dealID, err)
	}
}

// PrepareDirectSale creates a signed BRC-369 keyed DisclosureSale offer for (shard, seq),
// enforces the unified fail-closed sell egress gate (RCA-1), stores offloaded >16 KiB ciphertexts in
// `bstore`/CHIRP (while keeping <=16 KiB ciphertexts inline AND CHIRP-backed), and returns the offer + reveal key k.
func (e *Engine) PrepareDirectSale(ctx context.Context, shard string, seq int64, priceSats uint64, buyerPub string) (*contracts.KeyedSaleOffer, [32]byte, string, error) {
	if e.keyInitErr != nil {
		return nil, [32]byte{}, "", e.keyInitErr
	}
	if e.signer == nil {
		return nil, [32]byte{}, "", fmt.Errorf("market: sale signer unavailable")
	}
	sellerPrincipal := policy.Principal{Type: "Agent", ID: "market-seller", Level: 0}
	recalled, err := e.mem.Recall(ctx, memory.RecallInput{
		Shard:                shard,
		Principal:            sellerPrincipal,
		Action:               "disclose",
		DisallowBorg:         true,
		VerifySPV:            false,
		AllowUnanchoredDraft: true,
	})
	if err != nil {
		return nil, [32]byte{}, "", err
	}
	var target *memory.RecalledFragment
	for i := range recalled {
		if recalled[i].Seq == seq {
			cp := recalled[i]
			target = &cp
			break
		}
	}
	if target == nil {
		return nil, [32]byte{}, "", fmt.Errorf("market: fragment %s#%d not found or unauthorized", shard, seq)
	}
	var listing *store.SellListing
	if e.mem.DB() != nil {
		var lErr error
		listing, lErr = e.mem.DB().GetSellListing(shard) //nolint:contextcheck // external non-ctx dependency
		if lErr != nil {
			return nil, [32]byte{}, "", fmt.Errorf("market: load sell listing for %s: %w", shard, lErr)
		}
	}
	return e.PrepareDirectSaleWithFragment(ctx, *target, listing, priceSats, buyerPub)
}

// PrepareDirectSaleWithFragment builds and signs a BRC-369 KeyedSaleOffer directly from an
// already-recalled RecalledFragment, avoiding a redundant full-shard Recall on Seller quote hot paths.
func (e *Engine) PrepareDirectSaleWithFragment(ctx context.Context, target memory.RecalledFragment, listing *store.SellListing, priceSats uint64, buyerPub string) (*contracts.KeyedSaleOffer, [32]byte, string, error) {
	if e.keyInitErr != nil {
		return nil, [32]byte{}, "", e.keyInitErr
	}
	if e.signer == nil {
		return nil, [32]byte{}, "", fmt.Errorf("market: sale signer unavailable")
	}
	shard := target.Shard
	seq := target.Seq
	sellerPrincipal := policy.Principal{Type: "Agent", ID: "market-seller", Level: 0}
	if dec, cErr := e.mem.AuthorizeAction(sellerPrincipal, "disclose", policy.Resource{
		Type:  "Fragment",
		ID:    fmt.Sprintf("%s#%d", target.Shard, target.Seq),
		Level: int64(target.Level),
		Shard: target.Shard,
		Class: target.Class,
	}); cErr != nil || !dec.Allow {
		return nil, [32]byte{}, "", fmt.Errorf("market: cedar policy denied disclose of %s#%d", shard, seq)
	}
	if listing == nil {
		listing = &store.SellListing{Shard: shard, AllowRaw: true, Active: true}
	}
	if eval := e.mem.EvaluateSellableFragment(ctx, target, listing, false, "", time.Now().Unix()); !eval.Allowed {
		return nil, [32]byte{}, "", fmt.Errorf("market: fragment %s#%d blocked from sale (%s)", shard, seq, eval.Reason)
	}
	var capBuf bytes.Buffer
	if _, err := e.mem.ExportFragmentCapsuleStream(ctx, &capBuf, shard, seq, &memory.CapsuleExportOpts{
		SelfContained: true,
		SignExport:    true,
	}); err != nil {
		return nil, [32]byte{}, "", fmt.Errorf("market: export fragment .nkt capsule %s#%d: %w", shard, seq, err)
	}
	capBytes := capBuf.Bytes()
	expiresAt := uint64(time.Now().Add(time.Hour).Unix())
	rateSatKB := uint64(100)
	if e.mem != nil && e.mem.Chain() != nil {
		if r := e.mem.Chain().FeeRateSatPerKB(ctx); r > rateSatKB {
			rateSatKB = r
		}
	}
	maxClaimFee := max(uint64(600), (1200*rateSatKB/1000)*3)
	offer, err := contracts.CreateKeyedSaleOfferWithSigner(
		e.signer.PubHex(),
		e.signer.SignDigest,
		capBytes,
		priceSats,
		expiresAt+3600,
		maxClaimFee,
		expiresAt,
		buyerPub,
		target.Leaf,
		true,
	)
	if err != nil {
		return nil, [32]byte{}, "", err
	}
	offer.PayloadFormat = "nkt"
	br := e.getBroker()
	isNATSeller := br != nil && br.PublicURL() == ""
	ctBytes, _ := hex.DecodeString(offer.CiphertextHex)
	chirpURL, _, hashes, err := bstack.StoreChirpWithHashes(e.mem.Objects(), ctBytes)
	if err != nil {
		return nil, [32]byte{}, "", err
	}
	e.mem.AllowPublicChirpHashes(hashes...) //nolint:contextcheck // external non-ctx dependency
	if isNATSeller && br != nil && br.disc != nil {
		if providers := br.disc.ConfiguredBstoreProviders(); len(providers) > 0 {
			if uErr := br.disc.UploadChirpObjects(ctx, providers, e.mem.Objects(), hashes); uErr != nil {
				log.Printf("market: stage NAT seller capsule chirp on bstore provider: %v", uErr)
			}
		}
	}
	return offer, offer.ContentKey(), chirpURL, nil
}
