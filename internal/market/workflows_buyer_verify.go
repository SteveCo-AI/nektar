package market

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/discovery"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/memrepo"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

type buyerVerifyInput struct {
	DealID      string         `json:"dealId"`
	Want        bstack.WantAd  `json:"want"`
	TargetShard string         `json:"targetShard"`
	Chosen      bstack.OfferAd `json:"chosen"`
	PaymentTxID string         `json:"paymentTxid"`
	MatchAudit  *MatchAudit    `json:"matchAudit,omitempty"`
	Sig         ClaimSignal    `json:"sig"`
}

func (a *workflowActivities) BuyerVerifyAndCommit(ctx context.Context, in buyerVerifyInput) (buyerVerifyResult, error) {
	return a.eng.buyerVerifyAndCommit(ctx, in)
}

// recoverLateBuyerClaim settles an expired-wait buyer deal whose funds are live on-chain (`PaymentTxID != ""`)
// when a late seller `reveal_key` or `EscrowGuardian` on-chain key extraction arrives (STATE-3).
func (e *Engine) recoverLateBuyerClaim(ctx context.Context, existing store.DealRecord, sig ClaimSignal) (bool, error) {
	if existing.Status == "settled" {
		return true, nil
	}
	var want bstack.WantAd
	if len(existing.WantJSON) > 0 {
		_ = json.Unmarshal(existing.WantJSON, &want)
	}
	var chosen bstack.OfferAd
	if len(existing.ChosenOfferJSON) > 0 {
		_ = json.Unmarshal(existing.ChosenOfferJSON, &chosen)
	}
	if chosen.OfferID == "" && len(chosen.SaleOffer) == 0 {
		return false, fmt.Errorf("market: late claim for deal %s missing persisted ChosenOfferJSON", existing.DealID)
	}
	var matchAudit *MatchAudit
	if len(existing.MatchAuditJSON) > 0 {
		var ma MatchAudit
		if json.Unmarshal(existing.MatchAuditJSON, &ma) == nil {
			matchAudit = &ma
		}
	}
	res, err := e.buyerVerifyAndCommit(ctx, buyerVerifyInput{
		DealID:      existing.DealID,
		Want:        want,
		TargetShard: existing.Shard,
		Chosen:      chosen,
		PaymentTxID: existing.PaymentTxID,
		MatchAudit:  matchAudit,
		Sig:         sig,
	})
	if err != nil {
		return false, err
	}
	if res.FailedReason != "" {
		return false, fmt.Errorf("market: late claim verification failed for %s: %s", existing.DealID, res.FailedReason)
	}
	return true, nil
}

type verifiedBuyerPayload struct {
	plaintext         []byte
	deliveredText     string
	isCapsuleDelivery bool
	verifiedCap       *memrepo.MemoryCapsule
	verifiedCapRes    *memrepo.CapsuleVerifyReport
}

type buyerGradeEval struct {
	claimedNMU       nmu.Spec
	gradeVer         nmu.GradeVerification
	bondVerified     bool
	mangleConsistent bool
}

func (e *Engine) buyerVerifyAndCommit(rctx context.Context, in buyerVerifyInput) (buyerVerifyResult, error) {
	now := time.Now().Unix()
	targetShard := resolveBuyerTargetShard(in.TargetShard, in.Want)

	var disc *discovery.Service
	if br := e.getBroker(); br != nil {
		disc = br.disc
	}
	plaintext, resolvedKeyHex, anchorMemo, failReason := verifySaleDelivery(rctx, saleDeliveryVerifyInput{
		mem:            e.mem,
		disc:           disc,
		pol:            e.policy,
		dealID:         in.DealID,
		chosen:         in.Chosen,
		contentKeyHex:  in.Sig.ContentKeyHex,
		claimTxBEEFHex: in.Sig.ClaimTxBEEFHex,
		ciphertextHex:  in.Sig.CiphertextHex,
		proofBundle:    in.Sig.ProofBundle,
	})
	if failReason != "" {
		return buyerVerifyResult{NowUnix: now, FailedReason: failReason}, nil
	}
	in.Sig.ContentKeyHex = resolvedKeyHex

	payload, capFail := e.decodeDeliveredPayload(rctx, plaintext, in.Chosen, in.Sig, anchorMemo)
	if capFail != "" {
		return buyerVerifyResult{NowUnix: now, FailedReason: capFail}, nil
	}

	gEval := e.evaluateDeliveredGrade(rctx, in.Want, in.Chosen, in.Sig, payload.deliveredText, now)
	if err := e.commitDeliveredKnowledge(rctx, buyerCommitKnowledgeInput{
		dealID:      in.DealID,
		want:        in.Want,
		chosen:      in.Chosen,
		sig:         in.Sig,
		targetShard: targetShard,
		payload:     payload,
		gEval:       gEval,
		now:         now,
	}); err != nil {
		return buyerVerifyResult{}, err
	}

	dealReceipt, dealReceiptJSON, rcptFail := e.buildAndVerifyBuyerReceipt(rctx, in, gEval.claimedNMU, now)
	if rcptFail != "" {
		return buyerVerifyResult{NowUnix: now, FailedReason: rcptFail}, nil
	}

	if err := e.persistSettledBuyerDeal(rctx, buyerSettlePersistInput{
		in:              in,
		targetShard:     targetShard,
		payload:         payload,
		gEval:           gEval,
		dealReceipt:     dealReceipt,
		dealReceiptJSON: dealReceiptJSON,
		now:             now,
	}); err != nil {
		return buyerVerifyResult{}, err
	}
	if br := e.getBroker(); br != nil {
		br.notify("deal_settled", map[string]any{"role": "buyer", "dealId": in.DealID, "txid": in.PaymentTxID, "sats": in.Chosen.PriceSats, "shard": targetShard})
	}
	return buyerVerifyResult{NowUnix: now, DeliveredText: payload.deliveredText, TargetShard: targetShard, DealReceipt: dealReceipt}, nil
}

func resolveBuyerTargetShard(targetShardIn string, want bstack.WantAd) string {
	if s := strings.TrimSpace(targetShardIn); s != "" {
		return s
	}
	dom := "ops"
	if len(want.Domains) > 0 {
		dom = want.Domains[0]
	}
	return "market/" + dom
}

func (e *Engine) decodeDeliveredPayload(
	rctx context.Context,
	plaintext []byte,
	chosen bstack.OfferAd,
	sig ClaimSignal,
	anchorMemo *contracts.AnchorBatchMemo,
) (verifiedBuyerPayload, string) {
	isCapsule := memrepo.IsCapsuleBytes(plaintext) || strings.EqualFold(strings.TrimSpace(chosen.PayloadFormat), "nkt")
	if !isCapsule {
		return verifiedBuyerPayload{plaintext: plaintext, deliveredText: string(plaintext)}, ""
	}
	capOpts := memrepo.CapsuleVerifyOpts{
		Objects:    e.mem.Objects(),
		Tracker:    e.mem.Chain().Tracker(),
		MemoryMode: e.mem.Chain().Network() == "memory",
	}
	if anchorMemo != nil && anchorMemo.State != nil && sig.ProofBundle != nil && len(sig.ProofBundle.AnchorBEEF) > 0 {
		capOpts.PreverifiedAnchor = &memrepo.PreverifiedAnchorHint{
			TxID:        anchorMemo.AnchorTxID,
			BeefSHA256:  sha256.Sum256(sig.ProofBundle.AnchorBEEF),
			State:       anchorMemo.State,
			Settled:     anchorMemo.Result.Settled,
			BlockHeight: anchorMemo.Result.BlockHeight,
		}
	}
	decCap, capVer, cErr := memrepo.VerifyCapsuleStream(rctx, bytes.NewReader(plaintext), capOpts)
	if cErr != nil || capVer == nil || !capVer.OK {
		reason := "invalid .nkt capsule payload"
		if cErr != nil {
			reason = cErr.Error()
		} else if capVer != nil && capVer.Reason != "" {
			reason = capVer.Reason
		}
		return verifiedBuyerPayload{}, "delivered .nkt capsule verification failed: " + reason
	}
	deliveredText := extractCapsulePreviewText(decCap)
	return verifiedBuyerPayload{
		plaintext:         plaintext,
		deliveredText:     deliveredText,
		isCapsuleDelivery: true,
		verifiedCap:       decCap,
		verifiedCapRes:    capVer,
	}, ""
}

func extractCapsulePreviewText(decCap *memrepo.MemoryCapsule) string {
	if len(decCap.Fragments) > 0 {
		return string(decCap.Fragments[0].Data)
	}
	for _, b := range decCap.Blobs {
		if !b.Redacted && !b.Encrypted && len(b.Inline) > 0 {
			return string(b.Inline)
		}
	}
	return ""
}

func (e *Engine) evaluateDeliveredGrade(
	rctx context.Context,
	want bstack.WantAd,
	chosen bstack.OfferAd,
	sig ClaimSignal,
	deliveredText string,
	now int64,
) buyerGradeEval {
	claimedNMU := offerNMUSpec(chosen)
	claimedOntID := strings.ToLower(strings.TrimSpace(chosen.OntologyID))
	if claimedOntID == "" {
		claimedOntID = strings.ToLower(strings.TrimSpace(want.OntologyID))
	}
	deliveredTriples := extractTriplesFromDeliveredText(deliveredText)
	var allowedPredicates map[string]struct{}
	if claimedOntID != "" && e.mem != nil {
		allowedPredicates = e.mem.ResolveOntologyPredicateSet(rctx, claimedOntID)
	}
	mangleConsistent := e.checkDeliveredTriplesConsistency(rctx, claimedOntID, deliveredTriples)
	bondVerified := false
	if chosen.BondOutpoint != "" && chosen.BondBEEFHex != "" && e.mem != nil && e.mem.Chain() != nil {
		bondVerified = VerifyOfferBondSats(rctx, chosen, e.mem.Chain()) > 0
	}
	ontMismatch := want.OntologyID != "" && chosen.OntologyID != "" && !strings.EqualFold(want.OntologyID, chosen.OntologyID)
	gradeVer := nmu.VerifyDeliveredGrade(claimedNMU, nmu.DeliveryObservation{
		HasCleanText:           strings.TrimSpace(deliveredText) != "",
		DistilledOrStructured:  len(deliveredTriples) > 0 || chosen.EdgesRoot != "" || claimedOntID != "",
		OntologyID:             claimedOntID,
		OntologyIDMismatch:     ontMismatch,
		Triples:                deliveredTriples,
		AllowedPredicates:      allowedPredicates,
		MangleConsistent:       mangleConsistent,
		EdgesRoot:              chosen.EdgesRoot,
		SPVVerified:            sig.ProofBundle != nil,
		MPEHasOntologyAndEdges: len(claimedOntID) == 64 && len(chosen.EdgesRoot) == 64,
		ActiveBondVerified:     bondVerified,
		NowUnix:                now,
	})
	return buyerGradeEval{
		claimedNMU:       claimedNMU,
		gradeVer:         gradeVer,
		bondVerified:     bondVerified,
		mangleConsistent: mangleConsistent,
	}
}

func (e *Engine) checkDeliveredTriplesConsistency(rctx context.Context, claimedOntID string, triples []reasoning.Triple) bool {
	if len(triples) == 0 || claimedOntID == "" || e.mem == nil {
		return true
	}
	loaded, lErr := e.mem.ResolveOntology(rctx, claimedOntID)
	if lErr != nil || loaded == nil || len(loaded.Rules) == 0 {
		return true
	}
	var atoms []string
	for _, tr := range triples {
		if ta, tErr := tr.ToMangleAtoms(); tErr == nil {
			atoms = append(atoms, ta...)
		}
	}
	rep, cErr := reasoning.CheckOntologyConsistency(atoms, loaded.Rules)
	return cErr == nil && (rep == nil || rep.Consistent)
}

type buyerCommitKnowledgeInput struct {
	dealID      string
	want        bstack.WantAd
	chosen      bstack.OfferAd
	sig         ClaimSignal
	targetShard string
	payload     verifiedBuyerPayload
	gEval       buyerGradeEval
	now         int64
}

func (e *Engine) commitDeliveredKnowledge(rctx context.Context, in buyerCommitKnowledgeInput) error {
	storedNMU := &nmu.Spec{
		Version:        nmu.SpecVersion,
		Grade:          in.gEval.gradeVer.AchievedGrade,
		UnitCount:      in.gEval.gradeVer.ActualUnits,
		FreshnessClass: in.gEval.claimedNMU.FreshnessClass,
		ValidUntilUnix: in.gEval.claimedNMU.ValidUntilUnix,
		SubjectVersion: in.gEval.claimedNMU.SubjectVersion,
		UsageRights:    nmu.EffectiveRights(in.gEval.claimedNMU.UsageRights),
		PricingMode:    nmu.EffectivePricingMode(in.gEval.claimedNMU.PricingMode),
		FeedURL:        in.gEval.claimedNMU.FeedURL,
		AdvisoryNote:   nmu.AdvisoryNMUNote,
	}
	autoAnchor := e.mem.Chain().Network() == "memory" && os.Getenv("NEKTAR_FAST_DEALS") != "1" && e.mem.Chain().BalanceSats() >= 250 //nolint:contextcheck // external non-ctx dependency
	if in.payload.isCapsuleDelivery {
		return e.commitDeliveredCapsule(rctx, in, storedNMU, autoAnchor)
	}
	dom := "ops"
	if len(in.want.Domains) > 0 {
		dom = in.want.Domains[0]
	}
	var extraParents []memrepo.ParentRef
	if in.sig.ProofBundle != nil {
		extraParents = append(extraParents, memrepo.ParentRef{
			CommitHash:  in.sig.ProofBundle.Leaf,
			AnchorTxID:  in.sig.ProofBundle.Anchor.TxID,
			AnchorVout:  in.sig.ProofBundle.Anchor.OutputIndex,
			RepoGenesis: in.sig.ProofBundle.Shard,
		})
	}
	targetOntology := e.resolveTargetCommitOntology(rctx, in.gEval.gradeVer.QuarantineEdges, in.chosen.OntologyID, in.want.OntologyID)
	dealRef := strings.TrimSpace(in.dealID)
	if dealRef == "" {
		dealRef = strings.TrimSpace(in.want.WantID)
	}
	if dealRef == "" {
		dealRef = shortPub(in.chosen.Pub)
	}
	remRes, rErr := e.mem.Remember(rctx, memory.RememberInput{
		Shard:           in.targetShard,
		Path:            fmt.Sprintf("market/%s-%s-%d.md", dom, shortPub(in.chosen.Pub), in.now),
		MediaType:       "text/markdown",
		Text:            in.payload.deliveredText,
		CommitMessage:   fmt.Sprintf("Market import (%s, %d sats from %s, grade %s)", dom, in.chosen.PriceSats, shortPub(in.chosen.Pub), in.gEval.gradeVer.AchievedGrade),
		ExtraParents:    extraParents,
		Source:          "market:" + dealRef,
		Class:           "market:" + dom,
		Ontology:        targetOntology,
		NMU:             storedNMU,
		GradeMismatch:   in.gEval.gradeVer.GradeMismatch,
		QuarantineEdges: in.gEval.gradeVer.QuarantineEdges,
		Tainted:         true, // F10: purchased external knowledge is ALWAYS marked tainted!
		AutoAnchor:      autoAnchor,
		Extra: map[string]string{
			"deal_id":    dealRef,
			"seller_pub": strings.ToLower(strings.TrimSpace(in.chosen.Pub)),
		},
	})
	if rErr == nil && remRes != nil && e.mem.DB() != nil {
		fragKey := fmt.Sprintf("%s:%d", in.targetShard, remRes.Seq)
		if dealRef != "" {
			_ = e.mem.DB().SetKV("frag_deal:"+fragKey, dealRef) //nolint:contextcheck // KV has no ctx
		}
		if sellerPub := strings.ToLower(strings.TrimSpace(in.chosen.Pub)); sellerPub != "" {
			_ = e.mem.DB().SetKV("frag_seller:"+fragKey, sellerPub) //nolint:contextcheck // KV has no ctx
		}
	}
	return rErr
}

func (e *Engine) commitDeliveredCapsule(rctx context.Context, in buyerCommitKnowledgeInput, storedNMU *nmu.Spec, autoAnchor bool) error {
	var (
		impRes *memory.CapsuleImportResult
		impErr error
	)
	if in.payload.verifiedCap != nil && in.payload.verifiedCapRes != nil && in.payload.verifiedCapRes.OK {
		impRes, impErr = e.mem.ImportVerifiedCapsule(rctx, in.payload.verifiedCap, in.payload.verifiedCapRes, in.targetShard, memrepo.DefaultBranch, true, nil)
	} else {
		impRes, impErr = e.mem.ImportCapsuleStream(rctx, bytes.NewReader(in.payload.plaintext), in.targetShard, memrepo.DefaultBranch, true, nil, nil)
	}
	if impErr != nil {
		return fmt.Errorf("market: import delivered .nkt capsule into %s: %w", in.targetShard, impErr)
	}
	dealRef := strings.TrimSpace(in.dealID)
	if dealRef == "" {
		dealRef = strings.TrimSpace(in.want.WantID)
	}
	sellerPubLower := strings.ToLower(strings.TrimSpace(in.chosen.Pub))
	if e.mem.DB() != nil && dealRef != "" {
		for _, sq := range impRes.ImportedSeqs {
			fragKey := fmt.Sprintf("%s:%d", in.targetShard, sq)
			_ = e.mem.DB().SetKV("frag_deal:"+fragKey, dealRef) //nolint:contextcheck // KV has no ctx
			if sellerPubLower != "" {
				_ = e.mem.DB().SetKV("frag_seller:"+fragKey, sellerPubLower) //nolint:contextcheck // KV has no ctx
			}
		}
	}
	if e.mem.DB() != nil && storedNMU != nil {
		for _, sq := range impRes.ImportedSeqs {
			if err := e.mem.DB().SaveFragmentNMUMeta(store.FragmentNMUMeta{ //nolint:contextcheck // external non-ctx dependency
				Shard:          in.targetShard,
				Seq:            sq,
				Grade:          string(storedNMU.Grade),
				UnitCount:      storedNMU.UnitCount,
				FreshnessClass: string(storedNMU.FreshnessClass),
				ValidUntilUnix: storedNMU.ValidUntilUnix,
				SubjectVersion: storedNMU.SubjectVersion,
				UsageRights:    string(nmu.EffectiveRights(storedNMU.UsageRights)),
				GradeMismatch:  in.gEval.gradeVer.GradeMismatch,
				UpdatedAt:      in.now,
			}); err != nil {
				return fmt.Errorf("market: save imported fragment NMU meta %s#%d: %w", in.targetShard, sq, err)
			}
		}
	}
	if autoAnchor && impRes.ImportedFrags > 0 {
		if _, aErr := e.mem.AnchorShard(rctx, in.targetShard); aErr != nil {
			return aErr
		}
	}
	return nil
}

func (e *Engine) resolveTargetCommitOntology(rctx context.Context, quarantine bool, chosenOnt, wantOnt string) string {
	if quarantine {
		return ""
	}
	for _, cand := range []string{strings.TrimSpace(chosenOnt), strings.TrimSpace(wantOnt)} {
		if cand == "" {
			continue
		}
		if _, _, lErr := e.mem.LoadDomainOntology(rctx, cand); lErr == nil {
			return cand
		}
	}
	return ""
}

func (e *Engine) buildAndVerifyBuyerReceipt(
	rctx context.Context,
	in buyerVerifyInput,
	claimedNMU nmu.Spec,
	now int64,
) (*DealReceipt, []byte, string) {
	if e.mem == nil || e.mem.Chain() == nil {
		return nil, nil, ""
	}
	buyerSignPub := e.salePubHex()
	expectedPayTxID := in.PaymentTxID
	if expectedPayTxID == "" {
		expectedPayTxID = in.Sig.ClaimTxID
	}
	hasSellerReceipt := in.Sig.DealReceipt != nil
	var dr DealReceipt
	if hasSellerReceipt {
		dr = *in.Sig.DealReceipt
		if fail := validateSellerDealReceipt(dr, in.DealID, in.Chosen, expectedPayTxID); fail != "" {
			return nil, nil, fail
		}
	} else {
		dr = e.newBuyerOnlyDealReceipt(in, buyerSignPub, expectedPayTxID, claimedNMU, now)
	}
	if sErr := SignDealReceiptBuyer(rctx, buyerSignPub, e.signSaleDigest, &dr); sErr != nil {
		if hasSellerReceipt {
			return nil, nil, "countersign bilateral deal receipt failed: " + sErr.Error()
		}
		return nil, nil, ""
	}
	if e.mem.DB() != nil && len(dr.PaymentBEEF) == 0 {
		if prevRec, gErr := e.mem.DB().GetDeal(in.DealID); gErr == nil && len(prevRec.PaymentBEEF) > 0 { //nolint:contextcheck // external non-ctx dependency
			dr.PaymentBEEF = prevRec.PaymentBEEF
		}
	}
	if hasSellerReceipt {
		if bvr := VerifyDealReceiptForNetwork(dr, activeMarketNet(e.mem.Chain()), true); !bvr.OK || !bvr.Bilateral {
			return nil, nil, "bilateral deal receipt verification failed: " + bvr.Error
		}
		if br := e.getBroker(); br != nil && br.isStarted() {
			drCopy := dr
			sellerEP := in.Chosen.SellerURL
			br.spawnTracked(10*time.Second, func(cCtx context.Context) { //nolint:contextcheck // bounded post-settle background delivery drained on Stop()
				e.DeliverBuyerCountersig(cCtx, drCopy, sellerEP)
			})
		} else {
			e.DeliverBuyerCountersig(rctx, dr, in.Chosen.SellerURL)
		}
	}
	dealReceiptJSON, _ := json.Marshal(dr)
	if err := EnqueueDealAudit(rctx, e.mem, dr); err != nil {
		log.Printf("market: commit buyer deal audit %s: %v", in.DealID, err)
	}
	return &dr, dealReceiptJSON, ""
}

func validateSellerDealReceipt(dr DealReceipt, dealID string, chosen bstack.OfferAd, expectedPayTxID string) string {
	if dr.SellerSig == "" {
		return "seller triple-entry deal receipt missing required sellerSig"
	}
	if vr := VerifyDealReceipt(dr, false); !vr.OK || !vr.SellerVerified {
		return "seller triple-entry deal receipt signature invalid: " + vr.Error
	}
	if (dr.DealID != dealID && (chosen.WantID == "" || dr.DealID != chosen.WantID)) ||
		dr.OfferID != chosen.OfferID ||
		!strings.EqualFold(dr.SellerPub, chosen.Pub) ||
		dr.PriceSats != chosen.PriceSats ||
		(expectedPayTxID != "" && !strings.EqualFold(dr.PaymentTxID, expectedPayTxID)) ||
		(chosen.KeyCommitHex != "" && !strings.EqualFold(dr.KeyCommitment, chosen.KeyCommitHex)) ||
		(chosen.Leaf != "" && !strings.EqualFold(dr.FragmentLeaf, chosen.Leaf)) {
		return "seller triple-entry deal receipt commercial fields mismatch agreed deal"
	}
	return ""
}

func (e *Engine) newBuyerOnlyDealReceipt(in buyerVerifyInput, buyerSignPub, expectedPayTxID string, claimedNMU nmu.Spec, now int64) DealReceipt {
	dr := DealReceipt{
		Version:       DealReceiptVersion,
		Net:           activeMarketNet(e.mem.Chain()),
		DealID:        in.DealID,
		OfferID:       in.Chosen.OfferID,
		BuyerPub:      buyerSignPub,
		SellerPub:     in.Chosen.Pub,
		Domains:       in.Want.Domains,
		PriceSats:     in.Chosen.PriceSats,
		WantHash:      sha256CanonicalHex(in.Want),
		PaymentTxID:   expectedPayTxID,
		KeyCommitment: in.Chosen.KeyCommitHex,
		FragmentLeaf:  in.Chosen.Leaf,
		SettledAt:     now,
	}
	if !claimedNMU.IsEmpty() {
		cp := claimedNMU
		dr.NMU = &cp
	}
	if e.policy != nil {
		dr.BuyerPolicyHash = e.policy.ActivePolicyHash()
	}
	if in.MatchAudit != nil {
		dr.MatchAuditHash = sha256CanonicalHex(in.MatchAudit)
	}
	return dr
}

type buyerSettlePersistInput struct {
	in              buyerVerifyInput
	targetShard     string
	payload         verifiedBuyerPayload
	gEval           buyerGradeEval
	dealReceipt     *DealReceipt
	dealReceiptJSON []byte
	now             int64
}

func (e *Engine) persistSettledBuyerDeal(rctx context.Context, p buyerSettlePersistInput) error {
	settledRec := store.DealRecord{
		DealID:          p.in.DealID,
		Role:            "buyer",
		Status:          "settled",
		Shard:           p.targetShard,
		DealReceiptJSON: p.dealReceiptJSON,
		PaymentTxID:     p.in.PaymentTxID,
		ClaimKeyHex:     p.in.Sig.ContentKeyHex,
		DeliveredText:   p.payload.deliveredText,
		CounterpartyPub: p.in.Chosen.Pub,
		PriceSats:       p.in.Chosen.PriceSats,
		Error:           "",
		UpdatedAt:       p.now,
	}
	if e.mem == nil || e.mem.DB() == nil {
		return nil
	}
	db := e.mem.DB()
	if err := db.SettleDealAndFulfillObligations( //nolint:contextcheck // external non-ctx dependency
		mergeDealOrNew(db, settledRec), //nolint:contextcheck // external non-ctx dependency
		[]string{ObligationID(p.in.DealID, ObligationRevealOwed), ObligationID(p.in.DealID, ObligationRefundClaimable)},
		nil,
	); err != nil {
		return err
	}
	e.publishDealEvent(p.in.DealID, "settled")
	e.recordBuyerPostSettlementTelemetry(rctx, db, p)
	return nil
}

func (e *Engine) recordBuyerPostSettlementTelemetry(rctx context.Context, db *store.DB, p buyerSettlePersistInput) {
	estSaved := max(int64(DefaultTokenCounter().CountTokens(p.payload.deliveredText))*8, 500)
	if err := db.RecordEconomicsEvent(store.EconomicsEventRow{ //nolint:contextcheck // external non-ctx dependency
		Kind:        "deal_buy",
		TokensSaved: estSaved,
		SatsDelta:   -int64(p.in.Chosen.PriceSats),
		OntologyID:  reputation.NormalizeOntologyID(p.in.Chosen.OntologyID),
		Shard:       p.targetShard,
		DealID:      p.in.DealID,
		CreatedAt:   p.now,
	}); err != nil {
		log.Printf("market: record buyer economics event %s: %v", p.in.DealID, err)
	}
	if p.dealReceipt == nil || p.in.Chosen.Pub == "" {
		return
	}
	// Never reward empty deliveries or NMU grade-inflated bait-and-switch with positive reputation.
	emptyDelivery := strings.TrimSpace(p.payload.deliveredText) == ""
	ontID := p.in.Chosen.OntologyID
	if ontID == "" {
		ontID = p.in.Want.OntologyID
	}
	if !p.gEval.mangleConsistent {
		netName := activeMarketNet(e.mem.Chain())
		normOnt := reputation.NormalizeOntologyID(ontID)
		_ = db.SetJSON("rep_contradiction:"+netName+":"+normOnt+":"+strings.ToLower(p.in.Chosen.Pub), reputation.ContradictionRecord{ //nolint:contextcheck // JSON KV has no ctx
			PeerPub:    strings.ToLower(p.in.Chosen.Pub),
			OntologyID: normOnt,
			Seq:        p.now,
		})
		db.BumpTrustEpoch()
	}
	slashAcc := p.gEval.gradeVer.SlashAccCapBP
	slashDisp := p.gEval.gradeVer.SlashDispCapBP
	if emptyDelivery {
		slashAcc = 2000
		slashDisp = 2000
	}
	scores := reputation.EvaluatePurchasedFragment(reputation.BuyerEvalInput{
		SellerPub:             p.in.Chosen.Pub,
		OntologyID:            ontID,
		SPVVerified:           p.in.Sig.ProofBundle != nil,
		MPEVerified:           !emptyDelivery,
		HasEvidenceSpans:      p.in.Chosen.EdgesRoot != "",
		HasPinnedOntology:     ontID != "",
		SellerBonded:          p.gEval.bondVerified,
		ContradictionDetected: !p.gEval.mangleConsistent,
		GroundedTriples:       int(p.gEval.gradeVer.ActualUnits),
		GradeMismatch:         p.gEval.gradeVer.GradeMismatch || emptyDelivery,
		SlashAccCapBP:         slashAcc,
		SlashDispCapBP:        slashDisp,
		SlashProvCapBP:        p.gEval.gradeVer.SlashProvCapBP,
	})
	if _, err := e.EmitPostDealAttestation(rctx, reputation.RoleBuyerRatesSeller, *p.dealReceipt, ontID, scores, p.in.Want.Domains); err != nil {
		if !strings.Contains(err.Error(), "already bound") {
			log.Printf("market: emit buyer post-deal attestation %s: %v", p.in.DealID, err)
		}
	}
}

func offerNMUSpec(o bstack.OfferAd) nmu.Spec {
	return nmu.Spec{
		Version:         nmu.SpecVersion,
		Grade:           nmu.NormalizeGrade(o.Grade),
		UnitCount:       o.UnitCount,
		SatsPer1kUnits:  o.SatsPer1kUnits,
		FreshnessClass:  nmu.NormalizeFreshness(o.FreshnessClass),
		ValidUntilUnix:  o.ValidUntilUnix,
		SubjectVersion:  strings.TrimSpace(o.SubjectVersion),
		UsageRights:     nmu.NormalizeRights(o.UsageRights),
		PricingMode:     nmu.NormalizePricingMode(o.PricingMode),
		SubscriptionSec: o.SubscriptionSec,
		FeedURL:         strings.TrimSpace(o.FeedURL),
	}
}

func extractTriplesFromDeliveredText(text string) []reasoning.Triple {
	var out []reasoning.Triple
	for rawLine := range strings.SplitSeq(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if atom, ok := reasoning.ParseGroundFact(line); ok && atom.Predicate.Symbol == "triple" && len(atom.Args) == 3 {
			unq := func(raw string) string {
				if s, err := strconv.Unquote(raw); err == nil {
					return s
				}
				return strings.TrimSpace(raw)
			}
			if fin, err := reasoning.FinalizeTriple(reasoning.Triple{
				Subject:   unq(atom.Args[0].String()),
				Predicate: unq(atom.Args[1].String()),
				Object:    unq(atom.Args[2].String()),
			}); err == nil {
				out = append(out, fin)
			}
			continue
		}
		if tr, ok := reasoning.ParseNTripleLine(line); ok {
			out = append(out, tr)
		}
	}
	return out
}
