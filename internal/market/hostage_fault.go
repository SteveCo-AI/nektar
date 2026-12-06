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
	"github.com/kryptokrates/nektar/internal/sandbox"
	"github.com/kryptokrates/nektar/internal/store"
)

func looksLikeDERSigHex(s string) bool {
	s = strings.TrimSpace(s)
	return len(s) >= 120 && len(s) <= 160 && strings.HasPrefix(strings.ToLower(s), "30")
}

// EmitAndBroadcastUnilateralFault solves the Hostage-Receipt Paradox: when a buyer broadcasts real
// BSV payment and the seller ghosts (timeout), delivers corrupt/unverifiable payload without
// countersigning DealReceipt, or fails post-payment delivery, this constructs a cryptographically
// verifiable `nektarfault1.*` bundle (attaching a non-secret BRC-29 DLEQ payee ownership proof when
// derivation metadata is present), records `blogs`, recomputes local EigenTrust immediately, and
// broadcasts a `RoleBuyerUnilateralFault` `nektarrep2.*` warning when seller commitment sig is present.
func (e *Engine) EmitAndBroadcastUnilateralFault(ctx context.Context, dealID, faultKind string, faultEvidence []byte) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil || e.mem.Chain() == nil {
		return "", errors.New("market: engine not initialized")
	}
	rec, err := e.mem.DB().GetDeal(strings.TrimSpace(dealID)) //nolint:contextcheck // store.DB has no ctx
	if err != nil {
		return "", fmt.Errorf("market: load deal %s for unilateral fault: %w", dealID, err)
	}
	if rec.Role != "buyer" || rec.PaymentTxID == "" || len(rec.PaymentBEEF) == 0 || rec.PriceSats == 0 {
		return "", errors.New("market: unilateral fault requires buyer deal with recorded paymentTxid, priceSats, and paymentBeef")
	}
	if len(rec.ChosenOfferJSON) == 0 {
		return "", errors.New("market: unilateral fault requires persisted seller OfferAd commitment")
	}
	chosen, commitSig, err := e.extractFaultOfferCommitment(rec)
	if err != nil {
		return "", err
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

	netName := activeMarketNet(e.mem.Chain())
	ontID := reputation.NormalizeOntologyID(chosen.OntologyID)
	var want bstack.WantAd
	if len(rec.WantJSON) > 0 {
		_ = json.Unmarshal(rec.WantJSON, &want)
		if ontID == reputation.GlobalOntologyID && want.OntologyID != "" {
			ontID = reputation.NormalizeOntologyID(want.OntologyID)
		}
	}
	price := rec.PriceSats
	if price == 0 {
		price = chosen.PriceSats
	}
	doms := chosen.Domains
	if len(doms) == 0 {
		doms = want.Domains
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
	return e.finalizeAndBroadcastUnilateralFault(ctx, fb, rec.PaymentDerivPrefix, rec.PaymentDerivSuffix, doms, commitSig != "")
}

func (e *Engine) extractFaultOfferCommitment(rec store.DealRecord) (bstack.OfferAd, string, error) {
	var chosen bstack.OfferAd
	var commitSig string
	var signedOff bstack.SignedOffer
	if json.Unmarshal(rec.ChosenOfferJSON, &signedOff) == nil && signedOff.Offer.OfferID != "" && signedOff.Sig != "" {
		chosen = signedOff.Offer
		commitSig = strings.TrimSpace(signedOff.Sig)
	} else if err := json.Unmarshal(rec.ChosenOfferJSON, &chosen); err != nil || chosen.OfferID == "" {
		return bstack.OfferAd{}, "", errors.New("market: invalid persisted chosen OfferAd")
	}
	if commitSig == "" && e.mem != nil && e.mem.DB() != nil {
		if kvSig, ok, _ := e.mem.DB().GetKV("offer_sig:" + chosen.OfferID); ok && strings.TrimSpace(kvSig) != "" {
			commitSig = strings.TrimSpace(kvSig)
		}
	}
	if commitSig == "" && looksLikeDERSigHex(rec.ClaimKeyHex) {
		commitSig = strings.TrimSpace(rec.ClaimKeyHex)
	}
	return chosen, commitSig, nil
}

// BoxPostPayFaultInput supplies payment and manifest evidence for a post-payment WASM Box failure.
type BoxPostPayFaultInput struct {
	Manifest    sandbox.SkillManifest
	SellerPub   string
	PaymentTxID string
	PaymentVout uint32
	PaymentBEEF []byte
	PaidSats    uint64
	DerivPrefix string
	DerivSuffix string
	FaultDetail string
}

// EmitBoxPostPayFault emits a cryptographically provable `FaultBoxPostPayFailure` unilateral fault
// whenever a buyer broadcasts real BSV payment for a WASM Box and the seller ghosts, returns a 4xx/5xx
// error, or omits/forges the signed `nektarx1.*` execution receipt.
func (e *Engine) EmitBoxPostPayFault(ctx context.Context, in BoxPostPayFaultInput) (string, error) {
	if e == nil || e.mem == nil || e.mem.DB() == nil || e.mem.Chain() == nil {
		return "", errors.New("market: engine not initialized")
	}
	txid := strings.ToLower(strings.TrimSpace(in.PaymentTxID))
	if txid == "" || len(in.PaymentBEEF) == 0 || in.PaidSats == 0 {
		return "", errors.New("market: box post-pay fault requires paymentTxid, paidSats, and paymentBeef")
	}
	man := in.Manifest
	man.Normalize()
	sellerPub := strings.ToLower(strings.TrimSpace(in.SellerPub))
	if sellerPub == "" {
		sellerPub = strings.ToLower(strings.TrimSpace(man.SellerPubHex))
	}
	if sellerPub == "" {
		sellerPub = strings.ToLower(strings.TrimSpace(man.AuthorPubHex))
	}
	buyerPub := strings.ToLower(strings.TrimSpace(e.salePubHex()))
	if buyerPub == "" || sellerPub == "" || buyerPub == sellerPub {
		return "", errors.New("market: box post-pay fault requires distinct buyer and seller pubkeys")
	}
	manBytes, err := core.CanonicalJSON(man)
	if err != nil {
		return "", err
	}
	netName := activeMarketNet(e.mem.Chain())
	fb := reputation.UnilateralFaultBundle{
		Version:          1,
		Net:              netName,
		FaultKind:        reputation.FaultBoxPostPayFailure,
		DealID:           "box-" + txid,
		OfferID:          "box:" + man.Name + ":" + man.Version,
		BuyerPub:         buyerPub,
		SellerPub:        sellerPub,
		OntologyID:       reputation.GlobalOntologyID,
		PriceSats:        in.PaidSats,
		PaymentTxID:      txid,
		PaymentVout:      in.PaymentVout,
		PaymentBEEF:      in.PaymentBEEF,
		SellerCommitment: manBytes,
		SellerCommitSig:  strings.TrimSpace(man.SignatureDERHex),
		FaultEvidence:    []byte(strings.TrimSpace(in.FaultDetail)),
		ObservedAt:       time.Now().Unix(),
	}
	return e.finalizeAndBroadcastUnilateralFault(ctx, fb, in.DerivPrefix, in.DerivSuffix, []string{"boxes"}, man.SignatureDERHex != "")
}

func (e *Engine) finalizeAndBroadcastUnilateralFault(
	ctx context.Context,
	fb reputation.UnilateralFaultBundle,
	derivPrefix, derivSuffix string,
	domains []string,
	broadcast bool,
) (string, error) {
	// Attach Chaum-Pedersen BRC-29 DLEQ proof so third parties verify Outputs[PaymentVout] paid SellerPub.
	if strings.TrimSpace(derivPrefix) != "" && strings.TrimSpace(derivSuffix) != "" {
		if dleq, dErr := e.mem.Chain().ProveBRC29PaymentOwnership(ctx, fb.SellerPub, derivPrefix, derivSuffix); dErr == nil {
			fb.DerivationPrefix = derivPrefix
			fb.DerivationSuffix = derivSuffix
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

	scores := reputation.EvaluateUnilateralFault(fb.SellerPub, fb.OntologyID, fb.FaultKind)
	att := reputation.Attestation{
		Version:          reputation.AttestationVersion,
		Net:              fb.Net,
		Seq:              1,
		EvidenceKind:     reputation.EvidenceUnilateralFault,
		Role:             reputation.RoleBuyerUnilateralFault,
		IssuerPub:        fb.BuyerPub,
		SubjectPub:       fb.SellerPub,
		OntologyID:       fb.OntologyID,
		DealID:           fb.DealID,
		DealReceiptHash:  digestHex,
		DealReceiptToken: faultToken,
		SettledSats:      fb.PriceSats,
		Scores:           scores,
		AdvisoryNote:     reputation.AdvisoryReputationNote,
		Timestamp:        fb.ObservedAt,
	}
	if err := reputation.SignAttestation(&att, fb.BuyerPub, func(dig []byte) ([]byte, error) {
		return e.signSaleDigest(ctx, dig)
	}); err != nil {
		return "", fmt.Errorf("market: sign unilateral fault attestation: %w", err)
	}
	if blogsSeq, aErr := CommitAttestationAudit(ctx, e.mem, AttestationAuditEntry{
		Net:             fb.Net,
		AttestHash:      att.AttestHash,
		Seq:             1,
		EvidenceKind:    att.EvidenceKind,
		Role:            att.Role,
		IssuerPub:       fb.BuyerPub,
		SubjectPub:      fb.SellerPub,
		OntologyID:      fb.OntologyID,
		DealID:          fb.DealID,
		DealReceiptHash: digestHex,
		SettledSats:     fb.PriceSats,
		CompositeBP:     scores.CompositeBP,
		DispBP:          scores.DispBP,
		Timestamp:       att.Timestamp,
	}); aErr == nil && blogsSeq > 0 {
		att.BlogsSeq = blogsSeq
		_ = reputation.SignAttestation(&att, fb.BuyerPub, func(dig []byte) ([]byte, error) {
			return e.signSaleDigest(ctx, dig)
		})
	}

	binding := &reputation.DealReceiptBinding{
		Net:          fb.Net,
		EvidenceKind: reputation.EvidenceUnilateralFault,
		DealID:       fb.DealID,
		ReceiptHash:  digestHex,
		BuyerPub:     fb.BuyerPub,
		SellerPub:    fb.SellerPub,
		OntologyID:   fb.OntologyID,
		PaymentTxID:  fb.PaymentTxID,
		PaymentVout:  fb.PaymentVout,
		PriceSats:    fb.PriceSats,
		SettledAt:    fb.ObservedAt,
	}
	var pinned map[string]bool
	if e.policy != nil {
		pinned = e.policy.PreferredSellersMap()
	}
	if err := RecordAndRecomputeAttestation(e.mem.DB(), fb.BuyerPub, &att, binding, pinned); err != nil { //nolint:contextcheck // store.DB has no ctx
		return "", err
	}
	tok, err := reputation.EncodeAttestationToken(att)
	if err != nil {
		return "", err
	}
	if !broadcast {
		return tok, nil
	}
	br := e.getBroker()
	if br == nil {
		return tok, nil
	}
	doms := domains
	if len(doms) == 0 {
		doms = []string{"ops"}
	}
	br.spawnTracked(10*time.Second, func(pCtx context.Context) { //nolint:contextcheck // broker tracked goroutine
		if err := br.PublishAttestation(pCtx, att, doms); err != nil {
			log.Printf("market: publish unilateral fault attestation %s: %v", att.AttestHash, err)
		}
	})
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
	// Broadcast the verified counter-proof across active Overlay Hubs so remote verifiers
	// refute any false unilateral non-delivery claim on this deal.
	if br := e.getBroker(); br != nil {
		var want bstack.WantAd
		if len(rec.WantJSON) > 0 {
			_ = json.Unmarshal(rec.WantJSON, &want)
		}
		doms := dr.Domains
		if len(doms) == 0 {
			doms = want.Domains
		}
		nextSeq := uint32(1)
		if prev, pErr := e.mem.DB().GetOwnAttestationForDeal(cp.Net, cp.SellerPub, dr.DealID, reputation.RoleSellerRatesBuyer); pErr == nil && prev.Seq > 0 {
			nextSeq = prev.Seq + 1
		}
		bScores := reputation.EvaluateBuyerCollaboration(reputation.SellerEvalInput{
			BuyerPub:          dr.BuyerPub,
			OntologyID:        want.OntologyID,
			HasPinnedOntology: want.OntologyID != "",
			CleanFirstPay:     true,
		})
		_, _ = e.EmitPostDealAttestationWithSeq(ctx, reputation.RoleSellerRatesBuyer, nextSeq, dr, want.OntologyID, bScores, doms)
		_ = br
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
	dealID := ""
	if len(frag.Provenance) > 0 {
		if prov, pErr := core.ParseProvenance(frag.Provenance); pErr == nil {
			if strings.HasPrefix(prov.Source, "market:") {
				dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "market:"))
			} else if strings.HasPrefix(prov.Source, "deal:") {
				dealID = strings.TrimSpace(strings.TrimPrefix(prov.Source, "deal:"))
			}
		}
	}
	if dealID == "" {
		if kvDeal, ok, _ := e.mem.DB().GetKV(fmt.Sprintf("frag_deal:%s:%d", shard, seq)); ok && strings.TrimSpace(kvDeal) != "" {
			dealID = strings.TrimSpace(kvDeal)
		}
	}
	if dealID == "" {
		return "", nil
	}
	if _, rErr := e.RecordTaskOutcomeAndReRate(ctx, dealID, 1, "contradicted: "+strings.TrimSpace(reason)); rErr != nil {
		return "", rErr
	}
	return dealID, nil
}
