package market

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/cschleiden/go-workflows/workflow"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/chain"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

func (a *workflowActivities) BuyerEvalPolicy(_ context.Context, dealID string, want bstack.WantAd, approvedOverrideID string) (buyerPolicyEval, error) {
	return a.eng.buyerEvalPolicy(dealID, want, approvedOverrideID) //nolint:contextcheck // external non-ctx dependency
}

func (a *workflowActivities) BuyerCollectOffers(ctx context.Context, dealID string, want bstack.WantAd, in BuyerDealInput) (buyerCollectResult, error) {
	return a.eng.buyerCollectOffers(ctx, dealID, want, in)
}

func (a *workflowActivities) BuyerRankAndMatch(ctx context.Context, dealID string, want bstack.WantAd, collectRes buyerCollectResult, bypassPolicy bool, approvedCapSats uint64) (buyerRankResult, error) {
	return a.eng.buyerRankAndMatch(ctx, dealID, want, collectRes, bypassPolicy, approvedCapSats)
}

func (e *Engine) buyerEvalPolicy(dealID string, want bstack.WantAd, approvedOverrideID string) (buyerPolicyEval, error) {
	now := time.Now().Unix()
	fj := e.FastJournal()
	if e.policy != nil {
		if fj != nil {
			fj.CachedPolicySync(e.mem.DB(), e.policy)
		} else if err := e.policy.Refresh(); err != nil {
			return buyerPolicyEval{}, err
		}
	}
	kill, maxDeal, maxDay, _, spent, buyerOK, _ := e.policy.Snapshot()
	if kill {
		wantJSON, _ := json.Marshal(want)
		if err := e.persistDealRecordChecked(store.DealRecord{
			DealID:   dealID,
			Role:     "buyer",
			Status:   "failed",
			WantJSON: wantJSON,
			Error:    "market: operator kill switch is engaged",
		}); err != nil {
			return buyerPolicyEval{}, err
		}
		return buyerPolicyEval{NowUnix: now, KillSwitch: true}, nil
	}
	bypass, approvedCap, err := e.consumeBuyerApprovalOverride(dealID, want.MaxSats, approvedOverrideID)
	if err != nil {
		return buyerPolicyEval{}, err
	}

	needsApproval, reason := e.checkBuyerPolicyNeedApproval(bypass, buyerOK, maxDeal, maxDay, spent, want)
	return buyerPolicyEval{
		NowUnix:         now,
		NeedsApproval:   needsApproval,
		ApprovalReason:  reason,
		BypassPolicy:    bypass,
		ApprovedCapSats: approvedCap,
	}, nil
}

func (e *Engine) consumeBuyerApprovalOverride(dealID string, maxSats uint64, approvedOverrideID string) (bool, uint64, error) {
	if approvedOverrideID == "" {
		return false, 0, nil
	}
	if e.mem == nil || e.mem.DB() == nil {
		return true, maxSats, nil
	}
	// STATE-7 fix: bind override consumption strictly to (dealID, MaxExtraSats) instead of infinite cap!
	appr, err := e.mem.DB().GetApproval(approvedOverrideID)
	if err != nil {
		return false, 0, workflow.NewPermanentError(fmt.Errorf("market: invalid approval override %q: %w", approvedOverrideID, err))
	}
	boundDealID := appr.DealID
	if boundDealID == "" {
		boundDealID = dealID
	}
	if cErr := e.mem.DB().ConsumeApprovalOverrideBounded(approvedOverrideID, boundDealID, maxSats, 0); cErr != nil {
		return false, 0, workflow.NewPermanentError(fmt.Errorf("market: invalid or already consumed approval override %q: %w", approvedOverrideID, cErr))
	}
	approvedCap := appr.MaxExtraSats
	if approvedCap == 0 {
		approvedCap = maxSats
	}
	return true, approvedCap, nil
}

func (e *Engine) checkBuyerPolicyNeedApproval(bypass, buyerOK bool, maxDeal, maxDay, spent uint64, want bstack.WantAd) (bool, string) {
	if bypass {
		return false, ""
	}
	domainErr := e.policy.CanSpendForDomains("", want.Domains, 0)
	switch {
	case !buyerOK:
		return true, "no active buyer policy approved (run `nektar policy approve --preset buyer` or approve in Dashboard)"
	case domainErr != nil:
		return true, domainErr.Error()
	case maxDeal == 0 || want.MaxSats > maxDeal:
		return true, fmt.Sprintf("requested maxSats (%d) exceeds buyer policy maxPerDeal (%d)", want.MaxSats, maxDeal)
	case maxDay == 0 || spent+want.MaxSats > maxDay:
		var rem uint64
		if maxDay > spent {
			rem = maxDay - spent
		}
		return true, fmt.Sprintf("requested maxSats (%d) exceeds remaining daily cap (%d)", want.MaxSats, rem)
	default:
		return false, ""
	}
}

func (e *Engine) buyerCollectOffers(rctx context.Context, dealID string, want bstack.WantAd, in BuyerDealInput) (buyerCollectResult, error) {
	now := time.Now().Unix()
	wantJSON, _ := json.Marshal(want)
	offers := e.filterVerifiedPresetOffers(rctx, want, in.Offers)
	if len(offers) > 0 {
		return buyerCollectResult{NowUnix: now, Offers: offers}, nil
	}
	return e.collectLiveBuyerOffers(rctx, dealID, want, wantJSON, in.CollectTimeout, now)
}

func (e *Engine) filterVerifiedPresetOffers(rctx context.Context, want bstack.WantAd, raw []bstack.OfferAd) []bstack.OfferAd {
	if len(raw) == 0 {
		return nil
	}
	verified := make([]bstack.OfferAd, 0, len(raw))
	for _, off := range raw {
		if e.isPresetOfferValid(rctx, want, off) {
			verified = append(verified, off)
		}
	}
	return verified
}

func (e *Engine) isPresetOfferValid(rctx context.Context, want bstack.WantAd, off bstack.OfferAd) bool {
	if len(off.SaleOffer) == 0 {
		return false
	}
	var so contracts.KeyedSaleOffer
	if json.Unmarshal(off.SaleOffer, &so) != nil {
		return false
	}
	buyerPub := want.Pub
	if buyerPub == "" {
		buyerPub = off.BuyerPub
	}
	if contracts.VerifySaleOffer(&so, buyerPub, off.Leaf) != nil {
		return false
	}
	if off.Pub != "" && !strings.EqualFold(so.SellerPub, off.Pub) {
		return false
	}
	if so.Config.Price != off.PriceSats {
		return false
	}
	if off.KeyCommitHex != "" && !strings.EqualFold(so.KeyCommitment, off.KeyCommitHex) {
		return false
	}
	return want.OntologyID == "" || standingOrderOntologyMatches(rctx, e.mem, want.OntologyID, true, off.OntologyID)
}

func (e *Engine) collectLiveBuyerOffers(rctx context.Context, dealID string, want bstack.WantAd, wantJSON []byte, collectTimeout time.Duration, now int64) (buyerCollectResult, error) {
	br := e.getBroker()
	if br == nil {
		if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID:   dealID,
			Role:     "buyer",
			Status:   "failed",
			WantJSON: wantJSON,
			Error:    "no eligible offers under policy",
		}); err != nil {
			return buyerCollectResult{}, err
		}
		return buyerCollectResult{NowUnix: now, PolicyRejected: true, Error: "no eligible offers under policy"}, nil
	}
	var activeHosts []string
	if br.Discovery() != nil {
		activeHosts = append([]string(nil), br.Discovery().ActiveHosts()...) //nolint:contextcheck // external non-ctx dependency
		sort.Strings(activeHosts)
	}
	if e.FastJournal() == nil {
		if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID:   dealID,
			Role:     "buyer",
			Status:   "collecting",
			WantJSON: wantJSON,
		}); err != nil {
			return buyerCollectResult{}, err
		}
	}
	offers, firstOfferMs, cErr := br.CollectOffersForWant(rctx, want, collectTimeout)
	if cErr != nil {
		if pErr := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID:   dealID,
			Role:     "buyer",
			Status:   "failed",
			WantJSON: wantJSON,
			Error:    cErr.Error(),
		}); pErr != nil {
			return buyerCollectResult{}, pErr
		}
		return buyerCollectResult{NowUnix: now, PolicyRejected: true, Error: cErr.Error()}, nil
	}
	if len(offers) == 0 {
		return e.recordNoOffersResult(dealID, want, wantJSON, activeHosts, now) //nolint:contextcheck // external non-ctx dependency
	}
	return buyerCollectResult{
		NowUnix:      now,
		Offers:       offers,
		ActiveHosts:  activeHosts,
		FirstOfferMs: firstOfferMs,
	}, nil
}

func (e *Engine) recordNoOffersResult(dealID string, want bstack.WantAd, wantJSON []byte, activeHosts []string, now int64) (buyerCollectResult, error) {
	dom := "ops"
	if len(want.Domains) > 0 {
		dom = want.Domains[0]
	}
	if e.mem != nil && e.mem.DB() != nil {
		if err := e.mem.DB().RecordUnmatchedWant(store.UnmatchedWantRecord{
			WantID:  dealID,
			Domain:  dom,
			Query:   want.Query,
			MaxSats: want.MaxSats,
		}); err != nil {
			log.Printf("market: record unmatched want %s: %v", dealID, err)
		}
	}
	msg := fmt.Sprintf("no valid offers received for domain %q", dom)
	if err := e.persistDealRecordChecked(store.DealRecord{
		DealID:   dealID,
		Role:     "buyer",
		Status:   "expired",
		WantJSON: wantJSON,
		Error:    msg,
	}); err != nil {
		return buyerCollectResult{}, err
	}
	return buyerCollectResult{NowUnix: now, NoOffers: true, ActiveHosts: activeHosts, Error: msg}, nil
}

func (e *Engine) buyerRankAndMatch(rctx context.Context, dealID string, want bstack.WantAd, collectRes buyerCollectResult, bypassPolicy bool, approvedCapSats uint64) (buyerRankResult, error) {
	now := time.Now().Unix()
	wantJSON, _ := json.Marshal(want)
	fj := e.FastJournal()
	if e.policy != nil {
		if fj != nil {
			fj.CachedPolicySync(e.mem.DB(), e.policy) //nolint:contextcheck // external non-ctx dependency
		} else if err := e.policy.Refresh(); err != nil { //nolint:contextcheck // external non-ctx dependency
			return buyerRankResult{}, err
		}
	}
	reps := e.loadLegacyReputationMap(fj) //nolint:contextcheck // external non-ctx dependency
	var rankPol *Policy
	if !bypassPolicy {
		rankPol = e.policy
	}
	eligibleOffers := filterOffersByApprovedCap(collectRes.Offers, bypassPolicy, approvedCapSats)
	eligibleOffers, _ = e.filterAndVerifyCandidateOffersZK(rctx, want, eligibleOffers)
	if len(eligibleOffers) == 0 {
		return e.persistPolicyRejectedRank(fj, dealID, wantJSON, now) //nolint:contextcheck // external non-ctx dependency
	}
	verifiedBonds := e.verifyCandidateOfferBonds(rctx, eligibleOffers)
	var rep6D map[string]reputation.Vector6D
	if fj == nil && e.mem != nil && e.mem.DB() != nil {
		_, vecs, _ := EvaluateTrustForOntology(e.mem.DB(), e.salePubHex(), want.OntologyID, e.policy, nil, nil) //nolint:contextcheck // external non-ctx dependency
		rep6D = vecs
	}
	ranked := RankOffersWith6DReputation(want, eligibleOffers, rankPol, reps, rep6D, verifiedBonds) //nolint:contextcheck // external non-ctx dependency
	if len(ranked) == 0 {
		return e.persistPolicyRejectedRank(fj, dealID, wantJSON, now) //nolint:contextcheck // external non-ctx dependency
	}
	if fj == nil && e.mem != nil && len(ranked) >= 2 {
		ranked, _ = ApplyBuyerLocalSemanticRanking(rctx, e.mem, want, ranked, e.policy)
	}

	chosen := ranked[0].Offer
	var matchAudit *MatchAudit
	var matchAuditJSON []byte
	if m := e.Matcher(); m != nil {
		semOut, mErr := e.applyBuyerSemanticMatch(rctx, buyerMatchEvalCtx{
			fj: fj, dealID: dealID, want: want, wantJSON: wantJSON,
			ranked: ranked, reps: reps, firstOfferMs: collectRes.FirstOfferMs, now: now,
		}, m)
		if semOut.handled || mErr != nil {
			return semOut.earlyRes, mErr
		}
		chosen = semOut.chosen
		matchAudit = semOut.matchAudit
		matchAuditJSON = semOut.matchAuditJSON
	}

	candidates := buildTopKCandidates(chosen, ranked, 3)
	if fj == nil {
		chosenJSON, _ := json.Marshal(chosen)
		if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID:          dealID,
			Role:            "buyer",
			Status:          "offered",
			WantJSON:        wantJSON,
			ChosenOfferJSON: chosenJSON,
			MatchAuditJSON:  matchAuditJSON,
			CounterpartyPub: chosen.Pub,
			PriceSats:       chosen.PriceSats,
			ChirpURL:        chosen.ChirpURL,
			IsHubSeller:     chosen.IsHub,
			FirstOfferMs:    collectRes.FirstOfferMs,
		}); err != nil {
			return buyerRankResult{}, err
		}
	}
	return buyerRankResult{
		NowUnix:      now,
		Chosen:       &chosen,
		Candidates:   candidates,
		MatchAudit:   matchAudit,
		FirstOfferMs: collectRes.FirstOfferMs,
	}, nil
}

func (e *Engine) loadLegacyReputationMap(fj *FastMarketJournal) map[string]store.SellerReputation {
	reps := make(map[string]store.SellerReputation)
	if fj != nil || e.mem == nil || e.mem.DB() == nil {
		return reps
	}
	if list, lErr := e.mem.DB().ListReputations(); lErr == nil {
		for _, r := range list {
			reps[r.SellerPub] = r
		}
	}
	return reps
}

func filterOffersByApprovedCap(offers []bstack.OfferAd, bypassPolicy bool, approvedCapSats uint64) []bstack.OfferAd {
	if !bypassPolicy || approvedCapSats == 0 {
		return offers
	}
	filtered := make([]bstack.OfferAd, 0, len(offers))
	for _, off := range offers {
		if off.PriceSats <= approvedCapSats {
			filtered = append(filtered, off)
		}
	}
	return filtered
}

func (e *Engine) verifyCandidateOfferBonds(rctx context.Context, offers []bstack.OfferAd) map[string]uint64 {
	verifiedBonds := make(map[string]uint64)
	var port *chain.Port
	if e.mem != nil {
		port = e.mem.Chain()
	}
	for _, off := range offers {
		if off.BondOutpoint != "" && off.BondBEEFHex != "" {
			if sats := VerifyOfferBondSats(rctx, off, port); sats > 0 {
				verifiedBonds[off.OfferID] = sats
			}
		}
	}
	return verifiedBonds
}

func (e *Engine) persistPolicyRejectedRank(fj *FastMarketJournal, dealID string, wantJSON []byte, now int64) (buyerRankResult, error) {
	msg := "no eligible offers under policy"
	if fj == nil {
		if err := e.persistDealRecordChecked(store.DealRecord{
			DealID:   dealID,
			Role:     "buyer",
			Status:   "failed",
			WantJSON: wantJSON,
			Error:    msg,
		}); err != nil {
			return buyerRankResult{}, err
		}
	}
	return buyerRankResult{NowUnix: now, PolicyRejected: true, Error: msg}, nil
}

type buyerMatchEvalCtx struct {
	fj           *FastMarketJournal
	dealID       string
	want         bstack.WantAd
	wantJSON     []byte
	ranked       []ScoredOffer
	reps         map[string]store.SellerReputation
	firstOfferMs int64
	now          int64
}

type buyerSemanticOutcome struct {
	chosen         bstack.OfferAd
	matchAudit     *MatchAudit
	matchAuditJSON []byte
	earlyRes       buyerRankResult
	handled        bool
}

func (e *Engine) applyBuyerSemanticMatch(rctx context.Context, mc buyerMatchEvalCtx, m Matcher) (buyerSemanticOutcome, error) {
	mDec := m.MatchOffersForBuyer(rctx, mc.want, mc.ranked, mc.reps, e.policy)
	maCopy := mDec.Audit
	matchAudit := &maCopy
	matchAuditJSON, _ := json.Marshal(maCopy)
	if mDec.Verdict == "reject" || mDec.Chosen == nil {
		msg := mDec.Reason
		if msg == "" {
			msg = "no offers passed semantic matching policy"
		}
		if mc.fj == nil {
			if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
				DealID:         mc.dealID,
				Role:           "buyer",
				Status:         "failed",
				WantJSON:       mc.wantJSON,
				MatchAuditJSON: matchAuditJSON,
				Error:          msg,
			}); err != nil {
				return buyerSemanticOutcome{}, err
			}
		}
		return buyerSemanticOutcome{
			earlyRes: buyerRankResult{NowUnix: mc.now, PolicyRejected: true, Error: msg, MatchAudit: matchAudit},
			handled:  true,
		}, nil
	}
	chosen := *mDec.Chosen
	if mDec.Verdict == "escalate" {
		chosenJSON, _ := json.Marshal(chosen)
		if err := e.persistDealRecordChecked(store.DealRecord{ //nolint:contextcheck // external non-ctx dependency
			DealID:          mc.dealID,
			Role:            "buyer",
			Status:          "approval_pending",
			WantJSON:        mc.wantJSON,
			ChosenOfferJSON: chosenJSON,
			MatchAuditJSON:  matchAuditJSON,
			CounterpartyPub: chosen.Pub,
			PriceSats:       chosen.PriceSats,
			ChirpURL:        chosen.ChirpURL,
			IsHubSeller:     chosen.IsHub,
			FirstOfferMs:    mc.firstOfferMs,
			Error:           mDec.Reason,
		}); err != nil {
			return buyerSemanticOutcome{}, err
		}
		return buyerSemanticOutcome{
			earlyRes: buyerRankResult{
				NowUnix:          mc.now,
				NeedsEscalation:  true,
				EscalationReason: mDec.Reason,
				Chosen:           &chosen,
				Candidates:       buildTopKCandidates(chosen, mc.ranked, 3),
				MatchAudit:       matchAudit,
				FirstOfferMs:     mc.firstOfferMs,
			},
			handled: true,
		}, nil
	}
	return buyerSemanticOutcome{
		chosen:         chosen,
		matchAudit:     matchAudit,
		matchAuditJSON: matchAuditJSON,
	}, nil
}

func buildTopKCandidates(chosen bstack.OfferAd, ranked []ScoredOffer, k int) []bstack.OfferAd {
	if k <= 0 {
		k = 3
	}
	out := make([]bstack.OfferAd, 0, k)
	seen := make(map[string]bool, k)
	out = append(out, chosen)
	if chosen.OfferID != "" {
		seen[chosen.OfferID] = true
	}
	for _, ro := range ranked {
		if len(out) >= k {
			break
		}
		if ro.Offer.OfferID != "" && seen[ro.Offer.OfferID] {
			continue
		}
		if ro.Offer.OfferID == chosen.OfferID && ro.Offer.Pub == chosen.Pub {
			continue
		}
		if ro.Offer.OfferID != "" {
			seen[ro.Offer.OfferID] = true
		}
		out = append(out, ro.Offer)
	}
	return out
}
