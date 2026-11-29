package market

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/kryptokrates/nektar/internal/bstack"
)

const (
	// defaultLocalSemanticMaxBP caps Stage-1 local vector+BM25 offer relevance boosts so
	// fuzzy embeddings shortlist candidates without overpowering verified bonds, 6D reputation, or ZK proofs.
	defaultLocalSemanticMaxBP = int64(2500)
	// defaultLocalBM25MaxBP applies a tighter cap when Model2Vec is unavailable and only pure-Go BM25 runs.
	defaultLocalBM25MaxBP = int64(1500)
)

type buyerLocalTextScorer interface {
	ScoreTextsAgainstQueryBP(ctx context.Context, query string, docs []string) ([]int64, bool)
}

// ApplyBuyerLocalSemanticRanking applies a fast (<1 ms), bounded pure-Go Stage-1 local vector+BM25
// relevance boost to already policy- and ZK-verified offers before Stage-2 kev-0.8b top-12 evaluation.
//
// Safety invariants:
//   - Never hard-rejects offers; offers without descriptive metadata stay neutral (0 bp).
//   - Preserves BaseScoreBP untouched so Stage-2 kev-0.8b replaces Stage-1 with zero double-counting.
//   - Respects operator MaxRelevanceWeightBP (capped at defaultLocalSemanticMaxBP).
func ApplyBuyerLocalSemanticRanking(
	ctx context.Context,
	scorer buyerLocalTextScorer,
	want bstack.WantAd,
	ranked []ScoredOffer,
	pol *Policy,
) ([]ScoredOffer, bool) {
	if scorer == nil || len(ranked) < 2 || strings.TrimSpace(want.Query) == "" {
		return ranked, false
	}

	docs := make([]string, len(ranked))
	hasAnyText := false
	for i, so := range ranked {
		docs[i] = buildOfferSemanticText(so.Offer)
		if docs[i] != "" {
			hasAnyText = true
		}
	}
	if !hasAnyText {
		return ranked, false
	}

	rawBP, usedVec := scorer.ScoreTextsAgainstQueryBP(ctx, want.Query, docs)
	if len(rawBP) != len(ranked) {
		return ranked, false
	}
	capBP := resolveBuyerLocalCapBP(pol, usedVec)
	if capBP <= 0 {
		return ranked, false
	}

	out := make([]ScoredOffer, len(ranked))
	anyBoost := false
	for i, so := range ranked {
		item := so
		if item.BaseScoreBP == 0 {
			item.BaseScoreBP = item.ScoreBP
		}
		var localBP int64
		if docs[i] != "" {
			bp := clampLocalOfferBP(rawBP[i])
			localBP = (bp * capBP) / 10000
		}
		if localBP > 0 {
			anyBoost = true
			item.LocalSemanticBP = localBP
			item.ScoreBP = item.BaseScoreBP + localBP
			item.Reason = fmt.Sprintf("base=%d localSem=+%d", item.BaseScoreBP, localBP)
		}
		out[i] = item
	}
	if !anyBoost {
		return ranked, false
	}

	sort.SliceStable(out, func(i, j int) bool {
		if out[i].ScoreBP != out[j].ScoreBP {
			return out[i].ScoreBP > out[j].ScoreBP
		}
		ri := effectiveOfferUnitRate(out[i].Offer)
		rj := effectiveOfferUnitRate(out[j].Offer)
		if ri != rj {
			return ri < rj
		}
		if out[i].Offer.PriceSats != out[j].Offer.PriceSats {
			return out[i].Offer.PriceSats < out[j].Offer.PriceSats
		}
		return out[i].Offer.OfferID < out[j].Offer.OfferID
	})
	return out, true
}

func resolveBuyerLocalCapBP(pol *Policy, usedVec bool) int64 {
	maxRel := AIMatchingPolicy{}.Normalized(AIModeGated).MaxRelevanceWeightBP
	if pol != nil {
		if p := pol.AIMatchingPolicy(); p != nil {
			maxRel = p.Normalized(AIModeGated).MaxRelevanceWeightBP
		}
	}
	if maxRel <= 0 {
		return 0
	}
	if usedVec {
		return min(maxRel, defaultLocalSemanticMaxBP)
	}
	return min(maxRel, defaultLocalBM25MaxBP)
}

func buildOfferSemanticText(o bstack.OfferAd) string {
	desc := sanitizeUntrusted(o.Description, maxOfferDescChars)
	tags := meaningfulOfferTags(o.Tags)
	shard := sanitizeUntrusted(o.Shard, 128)
	if desc == "" && len(tags) == 0 && (shard == "" || isGenericOfferShard(shard)) {
		return ""
	}
	parts := make([]string, 0, 4)
	if desc != "" {
		parts = append(parts, desc)
	}
	if shard != "" && !isGenericOfferShard(shard) {
		readableShard := strings.NewReplacer("-", " ", "_", " ", "/", " ").Replace(shard)
		parts = append(parts, readableShard)
	}
	if len(tags) > 0 {
		parts = append(parts, strings.Join(tags, " "))
	}
	if doms := meaningfulOfferDomains(o.Domains); len(doms) > 0 {
		parts = append(parts, strings.Join(doms, " "))
	}
	return strings.TrimSpace(strings.Join(parts, " "))
}

func meaningfulOfferTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, raw := range tags {
		tag := strings.ToLower(strings.TrimSpace(sanitizeUntrusted(raw, 48)))
		if tag == "" || tag == "anchored" || tag == "fact" || tag == "note" ||
			strings.HasPrefix(tag, "grade:") || strings.HasPrefix(tag, "zk:") {
			continue
		}
		out = append(out, tag)
	}
	return out
}

func meaningfulOfferDomains(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		d := strings.ToLower(strings.TrimSpace(raw))
		if d == "" || d == "*" || d == "general" || d == "notes" || IsClusterDomain(d) {
			continue
		}
		out = append(out, strings.NewReplacer("-", " ", "_", " ").Replace(d))
	}
	return out
}

func isGenericOfferShard(shard string) bool {
	switch strings.ToLower(strings.TrimSpace(shard)) {
	case "", "general", "notes", "ops", "default", "welcome", "main", "memory":
		return true
	default:
		return false
	}
}

func clampLocalOfferBP(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > 10000 {
		return 10000
	}
	return v
}
