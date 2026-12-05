package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// EmitAndBroadcastUnilateralFault solves the Hostage-Receipt Paradox: when a buyer broadcasts real
// BSV payment and the seller ghosts (timeout), delivers corrupt/unverifiable payload without
// countersigning DealReceipt, or fails post-payment Box execution, this constructs a cryptographically
// verifiable `nektarfault1.*` bundle (attaching a non-secret BRC-29 DLEQ payee ownership proof when
// derivation metadata is present) and broadcasts a `RoleBuyerUnilateralFault` `nektarrep2.*` warning.
func (e *Engine) EmitAndBroadcastUnilateralFault(ctx context.Context, dealID, faultKind string, faultEvidence []byte) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil || e.mem.Chain() == nil {
		return "", errors.New("market: engine not initialized")
	}
	rec, err := e.mem.DB().GetDeal(strings.TrimSpace(dealID))
	if err != nil {
		return "", fmt.Errorf("market: load deal %s for unilateral fault: %w", dealID, err)
	}
	if rec.Role != "buyer" || rec.PaymentTxID == "" || len(rec.PaymentBEEF) == 0 {
		return "", errors.New("market: unilateral fault requires buyer deal with recorded paymentTxid and paymentBeef")
	}
	if len(rec.ChosenOfferJSON) == 0 {
		return "", errors.New("market: unilateral fault requires persisted seller OfferAd commitment")
	}
	var chosen bstack.OfferAd
	var commitSig string
	var signedOff bstack.SignedOffer
	if json.Unmarshal(rec.ChosenOfferJSON, &signedOff) == nil && signedOff.Offer.OfferID != "" && signedOff.Sig != "" {
		chosen = signedOff.Offer
		commitSig = strings.TrimSpace(signedOff.Sig)
	} else if err := json.Unmarshal(rec.ChosenOfferJSON, &chosen); err != nil || chosen.OfferID == "" {
		return "", errors.New("market: invalid persisted chosen OfferAd")
	}
	sellerPub := strings.ToLower(strings.TrimSpace(chosen.Pub))
	if sellerPub == "" {
		sellerPub = strings.ToLower(strings.TrimSpace(rec.CounterpartyPub))
	}
	buyerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	if buyerPub == "" || sellerPub == "" || buyerPub == sellerPub {
		return "", errors.New("market: unilateral fault requires distinct buyer and seller pubkeys")
	}
	offerCommitBytes, err := core.CanonicalJSON(chosen)
	if err != nil {
		return "", err
	}
	if commitSig == "" {
		commitSig = strings.TrimSpace(rec.ClaimKeyHex)
	}
	if commitSig == "" {
		return "", errors.New("market: seller OfferAd signature unavailable for unilateral fault")
	}

	netName := activeMarketNet(e.mem.Chain())
	ontID := reputation.NormalizeOntologyID(chosen.OntologyID)
	price := rec.PriceSats
	if price == 0 {
		price = chosen.PriceSats
	}
	fb := reputation.UnilateralFaultBundle{
		Version:          1,
		Net:              netName,
		FaultKind:        faultKind,
		DealID:           rec.DealID,
		OfferID:          chosen.OfferID,
		BuyerPub:         buyerPub,
		SellerPub:        sellerPub,
		OntologyID:       ontID,
		PriceSats:        price,
		PaymentTxID:      strings.ToLower(strings.TrimSpace(rec.PaymentTxID)),
		PaymentVout:      rec.PaymentOutputIndex,
		PaymentBEEF:      rec.PaymentBEEF,
		SellerCommitment: offerCommitBytes,
		SellerCommitSig:  commitSig,
		FaultEvidence:    faultEvidence,
		ObservedAt:       time.Now().Unix(),
	}
	// Attach Chaum-Pedersen BRC-29 DLEQ proof so third parties verify Outputs[PaymentVout] paid SellerPub.
	if rec.PaymentDerivPrefix != "" && rec.PaymentDerivSuffix != "" {
		if dleq, dErr := e.mem.Chain().ProveBRC29PaymentOwnership(ctx, sellerPub, rec.PaymentDerivPrefix, rec.PaymentDerivSuffix); dErr == nil {
			fb.DerivationPrefix = rec.PaymentDerivPrefix
			fb.DerivationSuffix = rec.PaymentDerivSuffix
			fb.ECDHSharedPoint = dleq.SharedPointHex
			fb.DLEQProof = dleq.ProofHex
		}
	}

	digestHex, err := reputation.SignUnilateralFault(&fb, func(dig []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, dig)
	})
	if err != nil {
		return "", fmt.Errorf("market: sign unilateral fault: %w", err)
	}
	faultToken, err := reputation.EncodeUnilateralFaultToken(fb)
	if err != nil {
		return "", fmt.Errorf("market: encode unilateral fault: %w", err)
	}

	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              netName,
		Seq:              1,
		EvidenceKind:     reputation.EvidenceUnilateralFault,
		Role:             reputation.RoleBuyerUnilateralFault,
		IssuerPub:        buyerPub,
		SubjectPub:       sellerPub,
		OntologyID:       ontID,
		DealID:           rec.DealID,
		DealReceiptHash:  digestHex,
		DealReceiptToken: faultToken,
		SettledSats:      price,
		Scores: reputation.Vector6D{
			SubjectPub:  sellerPub,
			OntologyID:  ontID,
			SubjectRole: reputation.SubjectRoleSeller,
			AccBP:       500,
			ConsBP:      1000,
			DispBP:      0, // Hard dispute slash (< SlashDisputeBP=4000 -> sybil_or_slashed)
			PredBP:      500,
			CollabBP:    0,
			ProvBP:      1000,
		},
		AdvisoryNote: reputation.AdvisoryReputationNote,
		Timestamp:    fb.ObservedAt,
	}
	if err := reputation.SignAttestation(&att, buyerPub, func(dig []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, dig)
	}); err != nil {
		return "", fmt.Errorf("market: sign unilateral fault attestation: %w", err)
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return "", err
	}

	binding := &reputation.DealReceiptBinding{
		Net:          netName,
		EvidenceKind: reputation.EvidenceUnilateralFault,
		DealID:       rec.DealID,
		ReceiptHash:  digestHex,
		BuyerPub:     buyerPub,
		SellerPub:    sellerPub,
		OntologyID:   ontID,
		PaymentTxID:  fb.PaymentTxID,
		PaymentVout:  fb.PaymentVout,
		PriceSats:    price,
		SettledAt:    fb.ObservedAt,
	}
	if _, err := SaveVerifiedAttestationWithChain(ctx, e.mem.DB(), e.mem.Chain(), netName, &att, binding); err != nil {
		return "", err
	}
	if br := e.getBroker(); br != nil {
		doms := chosen.Domains
		if len(doms) == 0 {
			doms = []string{"ops"}
		}
		br.spawnTracked(10*time.Second, func(pCtx context.Context) {
			if err := br.PublishAttestation(pCtx, att, doms); err != nil {
				log.Printf("market: publish unilateral fault attestation %s: %v", att.AttestHash, err)
			}
		})
	}
	return tok, nil
}

// EmitSellerCounterProofIfHonest builds a signed `nektarcounter1.*` counter-proof allowing an honest
// seller to refute a false non-delivery claim whenever the seller holds a bilateral DealReceipt.
func (e *Engine) EmitSellerCounterProofIfHonest(ctx context.Context, dealID string) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return "", errors.New("market: engine not initialized")
	}
	rec, err := e.mem.DB().GetDeal(strings.TrimSpace(dealID))
	if err != nil {
		return "", err
	}
	if len(rec.DealReceiptJSON) == 0 {
		return "", errors.New("market: no bilateral DealReceipt stored to refute unilateral fault")
	}
	var dr DealReceipt
	if err := json.Unmarshal(rec.DealReceiptJSON, &dr); err != nil {
		return "", err
	}
	if vr := VerifyDealReceipt(dr, true); !vr.OK || !vr.Bilateral {
		return "", errors.New("market: stored DealReceipt is not bilaterally countersigned")
	}
	drTok, err := EncodeDealReceiptToken(dr)
	if err != nil {
		return "", err
	}
	cp := reputation.SellerCounterProof{
		Version:          1,
		Net:              dr.Net,
		DealID:           dr.DealID,
		SellerPub:        strings.ToLower(strings.TrimSpace(dr.SellerPub)),
		BuyerPub:         strings.ToLower(strings.TrimSpace(dr.BuyerPub)),
		DealReceiptToken: drTok,
		Timestamp:        time.Now().Unix(),
	}
	if err := reputation.SignSellerCounterProof(&cp, func(dig []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, dig)
	}); err != nil {
		return "", err
	}
	cpTok, err := reputation.EncodeSellerCounterProofToken(cp)
	if err != nil {
		return "", err
	}
	if err := e.mem.DB().SaveUnilateralCounterProof(store.UnilateralCounterProofRow{
		Net:        cp.Net,
		DealID:     cp.DealID,
		SellerPub:  cp.SellerPub,
		ProofToken: cpTok,
		VerifiedAt: cp.Timestamp,
	}); err != nil {
		return "", fmt.Errorf("market: save unilateral counter-proof: %w", err)
	}
	return cpTok, nil
}

// EmitContradictionReRateForFragment traces a contradicted fragment (`_app_contradict` /
// `RefinementContradicts`) back to its originating purchased DealID (if any) and broadcasts a
// `Seq+1` negative `nektarrep2.*` re-rating attestation to close the post-hoc feedback loop.
func (e *Engine) EmitContradictionReRateForFragment(ctx context.Context, shard string, seq int64, reason string) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil {
		return "", nil
	}
	frag, err := e.mem.DB().GetFragment(shard, seq)
	if err != nil {
		return "", err
	}
	if len(frag.Provenance) == 0 {
		return "", nil
	}
	prov, err := core.ParseProvenance(frag.Provenance)
	if err != nil {
		return "", err
	}
	dealID := ""
	if strings.HasPrefix(prov.Source, "market:") {
		dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "market:"))
	} else if strings.HasPrefix(prov.Source, "deal:") {
		dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "deal:"))
	}
	if dealID == "" {
		return "", nil
	}
	if _, rErr := e.RecordTaskOutcomeAndReRate(ctx, dealID, 1, "contradicted: "+strings.TrimSpace(reason)); rErr != nil {
		return "", rErr
	}
	return dealID, nil
}
