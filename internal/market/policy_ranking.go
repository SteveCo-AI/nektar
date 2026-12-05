package market

import (
	"encoding/hex"
	"sort"
	"strings"
	"time"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/reputation"
)

// ScoredOffer ranks a candidate OfferAd deterministically using integer basis points.
type ScoredOffer struct {
	Offer           bstack.OfferAd `json:"offer"`
	ScoreBP         int64          `json:"scoreBp"`
	BaseScoreBP     int64          `json:"baseScoreBp,omitempty"`
	LocalSemanticBP int64          `json:"localSemanticBp,omitempty"`
	SemanticScoreBP int64          `json:"semanticScoreBp,omitempty"`
	ConfidenceBP    int64          `json:"confidenceBp,omitempty"`
	TrustTier       string         `json:"trustTier,omitempty"` // trusted | sandbox | unestablished
	RiskFlag        string         `json:"riskFlag,omitempty"`
	Reason          string         `json:"reason"`
}

// RankOffersWith6DReputation scores and sorts offers using deterministic integer basis points,
// incorporating NMU-1 unit-price normalization, commodity grades, ontology-scoped 6D reputation,
// volume-weighted Personalized EigenTrust, and on-chain checkpoint bonds (zero legacy 1D double-counting).
func RankOffersWith6DReputation(
	want bstack.WantAd,
	offers []bstack.OfferAd,
	pol *Policy,
	rep6D map[string]reputation.Vector6D,
	verifiedBondSats map[string]uint64,
) []ScoredOffer {
	return RankOffersWithTrustAnd6DAt(want, offers, pol, nil, rep6D, verifiedBondSats, time.Now().Unix())
}

// RankOffersWith6DReputationAt is the deterministic clock-injected form of RankOffersWith6DReputation.
func RankOffersWith6DReputationAt(
	want bstack.WantAd,
	offers []bstack.OfferAd,
	pol *Policy,
	rep6D map[string]reputation.Vector6D,
	verifiedBondSats map[string]uint64,
	nowUnix int64,
) []ScoredOffer {
	return RankOffersWithTrustAnd6DAt(want, offers, pol, nil, rep6D, verifiedBondSats, nowUnix)
}

// RankOffersWithTrustAnd6DAt enforces the Mangle TrustEvaluation gate (hard-dropping slashed/contradicted
// sellers and enforcing the Mainnet sandbox ceiling) before deterministic integer-bps scoring.
func RankOffersWithTrustAnd6DAt(
	want bstack.WantAd,
	offers []bstack.OfferAd,
	pol *Policy,
	trustEval *reputation.TrustEvaluation,
	rep6D map[string]reputation.Vector6D,
	verifiedBondSats map[string]uint64,
	nowUnix int64,
) []ScoredOffer {
	f := offerRankFilter{
		want:             want,
		pol:              pol,
		trustEval:        trustEval,
		rep6D:            rep6D,
		verifiedBondSats: verifiedBondSats,
		wantMinGrade:     nmu.NormalizeGrade(want.MinGrade),
		wantFresh:        nmu.NormalizeFreshness(want.FreshnessClass),
		wantRights:       nmu.NormalizeRights(want.RequiredRights),
		wantMode:         nmu.NormalizePricingMode(want.PricingMode),
		nowUnix:          nowUnix,
	}

	var cands []offerCand
	useUnitPricing := want.MaxSatsPer1kUnits > 0
	var maxObservedRate uint64

	for _, o := range offers {
		cand, hasUnits, ok := f.evalOffer(o)
		if !ok {
			continue
		}
		if hasUnits {
			useUnitPricing = true
		}
		if cand.unitRate > maxObservedRate {
			maxObservedRate = cand.unitRate
		}
		cands = append(cands, cand)
	}
	if len(cands) == 0 {
		return nil
	}

	rateCeiling := want.MaxSatsPer1kUnits
	if useUnitPricing && rateCeiling == 0 {
		rateCeiling = maxObservedRate
		if want.MaxSats > 0 {
			maxOneUnit := nmu.ComputeSatsPer1kUnits(want.MaxSats, 1)
			if maxOneUnit > rateCeiling {
				rateCeiling = maxOneUnit
			}
		}
	}

	ctxScore := offerScoreContext{
		want:             want,
		pol:              pol,
		trustEval:        trustEval,
		rep6D:            rep6D,
		verifiedBondSats: verifiedBondSats,
		useUnitPricing:   useUnitPricing,
		rateCeiling:      rateCeiling,
	}
	ranked := make([]ScoredOffer, 0, len(cands))
	for _, c := range cands {
		score := scoreCandidateOffer(c, ctxScore)
		ranked = append(ranked, ScoredOffer{
			Offer:       c.offer,
			ScoreBP:     score,
			BaseScoreBP: score,
			TrustTier:   c.trustTier,
			Reason:      "eligible",
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].ScoreBP != ranked[j].ScoreBP {
			return ranked[i].ScoreBP > ranked[j].ScoreBP
		}
		ri := effectiveOfferUnitRate(ranked[i].Offer)
		rj := effectiveOfferUnitRate(ranked[j].Offer)
		if ri != rj {
			return ri < rj
		}
		if ranked[i].Offer.PriceSats != ranked[j].Offer.PriceSats {
			return ranked[i].Offer.PriceSats < ranked[j].Offer.PriceSats
		}
		return ranked[i].Offer.OfferID < ranked[j].Offer.OfferID
	})
	return ranked
}

type offerRankFilter struct {
	want             bstack.WantAd
	pol              *Policy
	trustEval        *reputation.TrustEvaluation
	rep6D            map[string]reputation.Vector6D
	verifiedBondSats map[string]uint64
	wantMinGrade     nmu.Grade
	wantFresh        nmu.FreshnessClass
	wantRights       nmu.UsageRights
	wantMode         nmu.PricingMode
	nowUnix          int64
}

func (f offerRankFilter) evalOffer(o bstack.OfferAd) (offerCand, bool, bool) {
	if f.want.Net == "main" || f.want.Net == "testnet" {
		leafRaw, lErr := hex.DecodeString(strings.TrimSpace(o.Leaf))
		if lErr != nil || len(leafRaw) != 32 {
			return offerCand{}, false, false
		}
	}
	if f.want.MaxSats > 0 && o.PriceSats > f.want.MaxSats {
		return offerCand{}, false, false
	}
	if f.pol != nil && f.pol.CanSpendForDomains(o.Pub, f.want.Domains, o.PriceSats) != nil {
		return offerCand{}, false, false
	}
	pubLower := strings.ToLower(strings.TrimSpace(o.Pub))
	trustTier := "unestablished"
	hasBondOrZK := (f.verifiedBondSats != nil && f.verifiedBondSats[o.OfferID] >= reputation.DefaultMinBondSats) ||
		(o.ZKScheme != "" && len(o.ZKProofCBOR) > 0)
	if f.trustEval != nil {
		if f.trustEval.SybilOrSlashed[pubLower] {
			return offerCand{}, false, false
		}
		tier, allowed, _ := f.trustEval.EvaluateSellerAccess(pubLower, o.PriceSats, hasBondOrZK, reputation.DefaultMaxSandboxDealSats)
		trustTier = tier
		// On Mainnet when operator policy is active (not bypassed), strictly enforce the Mangle Sandbox ceiling!
		if f.want.Net == "main" && f.pol != nil && !o.IsHub && !allowed {
			return offerCand{}, false, false
		}
	}

	if nmu.IsExpired(nmu.FreshnessClass(o.FreshnessClass), o.ValidUntilUnix, f.nowUnix) {
		return offerCand{}, false, false
	}
	grade := nmu.NormalizeGrade(o.Grade)
	if f.wantMinGrade != "" && !nmu.MeetsMinGrade(grade, f.wantMinGrade) {
		return offerCand{}, false, false
	}
	if f.wantRights != "" && !nmu.MeetsRequiredRights(nmu.UsageRights(o.UsageRights), f.wantRights) {
		return offerCand{}, false, false
	}
	if f.wantFresh != "" && nmu.NormalizeFreshness(o.FreshnessClass) != f.wantFresh {
		return offerCand{}, false, false
	}
	if f.wantMode != "" && nmu.EffectivePricingMode(nmu.PricingMode(o.PricingMode)) != f.wantMode {
		return offerCand{}, false, false
	}
	rate := effectiveOfferUnitRate(o)
	if f.want.MaxSatsPer1kUnits > 0 && rate > f.want.MaxSatsPer1kUnits {
		return offerCand{}, false, false
	}
	hasUnits := grade != "" || o.UnitCount > 0 || o.SatsPer1kUnits > 0
	return offerCand{offer: o, unitRate: rate, grade: grade, trustTier: trustTier}, hasUnits, true
}

func effectiveOfferUnitRate(o bstack.OfferAd) uint64 {
	if o.SatsPer1kUnits > 0 {
		return o.SatsPer1kUnits
	}
	return nmu.ComputeSatsPer1kUnits(o.PriceSats, o.UnitCount)
}

type offerCand struct {
	offer     bstack.OfferAd
	unitRate  uint64
	grade     nmu.Grade
	trustTier string
}

type offerScoreContext struct {
	want             bstack.WantAd
	pol              *Policy
	trustEval        *reputation.TrustEvaluation
	rep6D            map[string]reputation.Vector6D
	verifiedBondSats map[string]uint64
	useUnitPricing   bool
	rateCeiling      uint64
}

func scoreCandidateOffer(c offerCand, sc offerScoreContext) int64 {
	o := c.offer
	score := scoreOfferPrice(c, sc.want, sc.useUnitPricing, sc.rateCeiling)
	if o.Direct {
		score += 1500
	}
	if o.KeyCommitHex != "" && o.ChirpURL != "" {
		score += 1500
	}
	hasZK := o.ZKScheme != "" && len(o.ZKProofCBOR) > 0
	if hasZK {
		score += 1500
	}
	if !o.IsHub {
		score += 250
	}
	if HasExactUserDomainOverlap(sc.want.Domains, o.Domains) {
		score += 4500
	}
	if sc.pol != nil && sc.pol.IsPreferredSeller(o.Pub) {
		score += 1000
	}
	rep6DBonus, feedPenalized := scoreOffer6DRep(o.Pub, sc.rep6D)
	score += rep6DBonus
	bondBonus, hasActiveBond := scoreOfferBond(o, sc.verifiedBondSats)
	score += bondBonus
	if sc.trustEval != nil {
		pubLower := strings.ToLower(strings.TrimSpace(o.Pub))
		if sc.trustEval.TrustedSellers[pubLower] {
			score += 1600
		}
	}
	score += scoreOfferGrade(c.grade, o.FeedURL, hasActiveBond, feedPenalized)
	return score
}

// ScoreOfferSellerStats computes a Day-1 cold-start quality adjustment (in basis points)
// from ls_nektar non-self verified buyer receipts so honest sellers with repeat buyers outrank
// 1-sat zero-history spam OfferAds even when a new buyer's personal EigenTrustBP is 0.
func ScoreOfferSellerStats(stats bstack.SellerQualityStats) int64 {
	if stats.VerifiedSlashes > stats.VerifiedSales {
		return -2500
	}
	var bonus int64
	if stats.UniqueBuyers >= 2 {
		bonus += min(int64(stats.UniqueBuyers)*300, 900)
	}
	if stats.RepeatBuyers >= 1 {
		bonus += min(int64(stats.RepeatBuyers)*450, 900)
	}
	if stats.VerifiedSlashes > 0 {
		bonus -= int64(stats.VerifiedSlashes) * 600
	}
	return bonus
}

func scoreOfferPrice(c offerCand, want bstack.WantAd, useUnitPricing bool, rateCeiling uint64) int64 {
	switch {
	case useUnitPricing && rateCeiling > 0:
		r := min(c.unitRate, rateCeiling)
		return int64(((rateCeiling - r) * 6000) / rateCeiling)
	case want.MaxSats > 0:
		return int64(((want.MaxSats - c.offer.PriceSats) * 6000) / want.MaxSats)
	default:
		return 3000
	}
}

func scoreOffer6DRep(pub string, rep6D map[string]reputation.Vector6D) (int64, bool) {
	if rep6D == nil {
		return 0, false
	}
	v, ok := rep6D[strings.ToLower(strings.TrimSpace(pub))]
	if !ok {
		return 0, false
	}
	var score int64
	if v.EigenTrustBP > 0 && v.CompositeBP > 0 {
		weighted := (v.CompositeBP * v.EigenTrustBP) / reputation.MaxBP
		score += (weighted * 1500) / reputation.MaxBP
	}
	if v.AttestCount > 0 && v.CompositeBP > 0 && (v.AccBP < 4000 || v.DispBP < 4000) {
		score -= 2000
	}
	feedPenalized := v.AttestCount > 0 && v.CompositeBP > 0 && (v.DispBP < 5000 || v.CollabBP < 5000)
	return score, feedPenalized
}

func scoreOfferBond(o bstack.OfferAd, verifiedBondSats map[string]uint64) (int64, bool) {
	if verifiedBondSats != nil {
		bondSats := verifiedBondSats[o.OfferID]
		if bondSats < 1000 {
			return 0, false
		}
		bondBonus := min(int64(bondSats/100), 750)
		return bondBonus, true
	}
	return 0, o.BondOutpoint != ""
}

func scoreOfferGrade(grade nmu.Grade, feedURL string, hasActiveBond, feedPenalized bool) int64 {
	switch grade {
	case nmu.GradeS:
		switch {
		case hasActiveBond && !feedPenalized && strings.TrimSpace(feedURL) != "":
			return 1300
		case hasActiveBond && !feedPenalized:
			return 900
		default:
			return 400
		}
	case nmu.GradeA:
		if hasActiveBond {
			return 900
		}
		return 400
	case nmu.GradeB:
		return 400
	default:
		return 0
	}
}
