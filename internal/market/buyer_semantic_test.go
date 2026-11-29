package market

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/jev"
	"github.com/kryptokrates/nektar/internal/store"
)

type stubBuyerTextScorer struct {
	usedVec bool
	scoreFn func(query, doc string) int64
}

func (s *stubBuyerTextScorer) ScoreTextsAgainstQueryBP(_ context.Context, query string, docs []string) ([]int64, bool) {
	out := make([]int64, len(docs))
	for i, d := range docs {
		if s.scoreFn != nil {
			out[i] = s.scoreFn(query, d)
		}
	}
	return out, s.usedVec
}

type stubTopicCosineScorer struct {
	sims map[string]float32
}

func (s *stubTopicCosineScorer) CosineSimilarities(_ context.Context, _ string, candidates []string) ([]float32, bool) {
	out := make([]float32, len(candidates))
	for i, c := range candidates {
		out[i] = s.sims[c]
	}
	return out, true
}

type stubBuyerJevEval struct {
	err       error
	seenIDs   []string
	respBuild func(req jev.Request) *jev.Response
}

func (s *stubBuyerJevEval) Evaluate(_ context.Context, req jev.Request) (*jev.Response, error) {
	if s.err != nil {
		return nil, s.err
	}
	if stMap, ok := req.State.(map[string]any); ok {
		if offers, ok := stMap["offers"].([]map[string]any); ok {
			for _, o := range offers {
				if desc, ok := o["description"].(string); ok {
					s.seenIDs = append(s.seenIDs, desc)
				}
			}
		}
	}
	if s.respBuild != nil {
		return s.respBuild(req), nil
	}
	return &jev.Response{Model: "kev-0.8b", Answers: map[string]jev.Answer{}}, nil
}

func TestBuyerLocalSemantic_OfflineSpamResistanceAndAuditTelemetry(t *testing.T) {
	want := bstack.WantAd{
		WantID:  "want-billing-1",
		Net:     "memory",
		Domains: []string{"ops"},
		Query:   "how to prevent double charging on stripe webhooks",
		MaxSats: 200,
	}
	offers := []bstack.OfferAd{
		{
			OfferID:     "off-cheap-spam",
			WantID:      want.WantID,
			Pub:         "02spam",
			Net:         "memory",
			Domains:     []string{"ops"},
			Shard:       "ops",
			PriceSats:   1,
			Description: "garden watering schedule and tomato fertilizer tips",
		},
		{
			OfferID:     "off-relevant",
			WantID:      want.WantID,
			Pub:         "02good",
			Net:         "memory",
			Domains:     []string{"ops"},
			Shard:       "billing-runbook",
			PriceSats:   50,
			Description: "Stripe webhook idempotency keys preventing duplicate customer charges",
		},
	}

	baseRanked := RankOffersWith6DReputation(want, offers, nil, nil, nil, nil)
	if len(baseRanked) != 2 || baseRanked[0].Offer.OfferID != "off-cheap-spam" {
		t.Fatalf("expected deterministic price rank to put 1-sat spam first, got %+v", baseRanked)
	}

	scorer := &stubBuyerTextScorer{
		usedVec: true,
		scoreFn: func(_, doc string) int64 {
			if strings.Contains(strings.ToLower(doc), "stripe") {
				return 9200
			}
			return 0
		},
	}

	stage1, applied := ApplyBuyerLocalSemanticRanking(context.Background(), scorer, want, baseRanked, nil)
	if !applied {
		t.Fatal("expected Stage-1 local semantic ranking to apply")
	}
	if stage1[0].Offer.OfferID != "off-relevant" {
		t.Fatalf("expected Stage-1 to promote off-relevant above 1-sat spam, got %s (scores: %+v)", stage1[0].Offer.OfferID, stage1)
	}
	if stage1[0].LocalSemanticBP <= 0 || stage1[0].BaseScoreBP == 0 || stage1[0].ScoreBP != stage1[0].BaseScoreBP+stage1[0].LocalSemanticBP {
		t.Fatalf("unexpected Stage-1 score breakdown: %+v", stage1[0])
	}

	// Offline kev-0.8b fallback preserves Stage-1 winner and BaseScoreBP/SemanticScoreBP audit telemetry.
	offlineMatcher := NewJevMatcher(&stubBuyerJevEval{err: errors.New("connection refused")}, JevMatcherOptions{DefaultMode: AIModeGated})
	dec := offlineMatcher.MatchOffersForBuyer(context.Background(), want, stage1, nil, nil)
	if dec.Verdict != "fallback" || dec.Chosen == nil || dec.Chosen.OfferID != "off-relevant" {
		t.Fatalf("expected fallback to pick Stage-1 winner off-relevant, got verdict=%s chosen=%+v", dec.Verdict, dec.Chosen)
	}
	if dec.Audit.BaseScoreBP != stage1[0].BaseScoreBP || dec.Audit.SemanticScoreBP != stage1[0].LocalSemanticBP {
		t.Fatalf("unexpected fallback audit scores: %+v (stage1=%+v)", dec.Audit, stage1[0])
	}

	// AIModeOff records model2vec+deterministic engine when Stage-1 boosted the winner.
	offMatcher := NewJevMatcher(nil, JevMatcherOptions{DefaultMode: AIModeOff})
	decOff := offMatcher.MatchOffersForBuyer(context.Background(), want, stage1, nil, nil)
	if decOff.Verdict != "allow" || decOff.Chosen.OfferID != "off-relevant" || decOff.Audit.Engine != "model2vec+deterministic" {
		t.Fatalf("unexpected AIModeOff decision: %+v", decOff)
	}
}

func TestBuyerLocalSemantic_PromotesRelevantOfferIntoTop12ForKev_AndNoDoubleCounting(t *testing.T) {
	want := bstack.WantAd{
		WantID:  "want-top12",
		Net:     "memory",
		Domains: []string{"ops"},
		Query:   "diagnose etcd raft leader election latency spikes",
		MaxSats: 200,
	}

	// 15 cheap off-topic offers push the slightly pricier exact match to rank #16 in Stage-0.
	offers := make([]bstack.OfferAd, 0, 16)
	for i := range 15 {
		offers = append(offers, bstack.OfferAd{
			OfferID:     fmt.Sprintf("off-noise-%02d", i),
			WantID:      want.WantID,
			Pub:         fmt.Sprintf("02noise%02d", i),
			Net:         "memory",
			Domains:     []string{"ops"},
			Shard:       "ops",
			PriceSats:   uint64(1 + i),
			Description: "generic weekly meeting minutes and coffee machine maintenance",
		})
	}
	offers = append(offers, bstack.OfferAd{
		OfferID:     "off-etcd-exact",
		WantID:      want.WantID,
		Pub:         "02etcd",
		Net:         "memory",
		Domains:     []string{"ops"},
		Shard:       "etcd-raft",
		PriceSats:   80,
		Description: "etcd raft leader election fsync disk latency diagnostics",
	})

	baseRanked := RankOffersWith6DReputation(want, offers, nil, nil, nil, nil)
	if baseRanked[15].Offer.OfferID != "off-etcd-exact" {
		t.Fatalf("expected off-etcd-exact to start at index 15 (outside top-12), got index 15 = %s", baseRanked[15].Offer.OfferID)
	}

	scorer := &stubBuyerTextScorer{
		usedVec: true,
		scoreFn: func(_, doc string) int64 {
			if strings.Contains(strings.ToLower(doc), "etcd") {
				return 9500
			}
			return 0
		},
	}
	stage1, applied := ApplyBuyerLocalSemanticRanking(context.Background(), scorer, want, baseRanked, nil)
	if !applied || stage1[0].Offer.OfferID != "off-etcd-exact" {
		t.Fatalf("expected Stage-1 to promote off-etcd-exact into top-12 (index 0), got applied=%v top=%s", applied, stage1[0].Offer.OfferID)
	}
	exactBaseBP := stage1[0].BaseScoreBP

	// Stage-2 kev-0.8b sees off-etcd-exact as o0 and replaces Stage-1 without double-counting!
	eval := &stubBuyerJevEval{
		respBuild: func(_ jev.Request) *jev.Response {
			sHigh, sLow := 4.0, 0.5
			cHigh := 0.95
			pLow, pFit := 0.02, 0.98
			ans := map[string]jev.Answer{
				"best_offer":       {Type: jev.TypeChoice, Choice: "o0", Confidence: f64p(0.95)},
				"policy_scope_fit": {Type: jev.TypeNoul, Noul: f64p(pFit)},
				"risk_flag":        {Type: jev.TypeChoice, Choice: "none", Probabilities: map[string]float64{"none": 0.98}},
			}
			for i := range maxBuyerJevOffers {
				oid := fmt.Sprintf("o%d", i)
				sc := sLow
				if i == 0 {
					sc = sHigh
				}
				ans["rel_"+oid] = jev.Answer{Type: jev.TypeScore, Score: &sc, Confidence: &cHigh}
				ans["susp_"+oid] = jev.Answer{Type: jev.TypeNoul, Noul: &pLow}
			}
			return &jev.Response{Model: "kev-0.8b", Answers: ans}
		},
	}
	matcher := NewJevMatcher(eval, JevMatcherOptions{DefaultMode: AIModeGated})
	dec := matcher.MatchOffersForBuyer(context.Background(), want, stage1, nil, nil)
	if dec.Verdict != "allow" || dec.Chosen == nil || dec.Chosen.OfferID != "off-etcd-exact" {
		t.Fatalf("expected kev-0.8b to evaluate & pick off-etcd-exact, got verdict=%s chosen=%+v", dec.Verdict, dec.Chosen)
	}
	top := dec.Ranked[0]
	if top.BaseScoreBP != exactBaseBP {
		t.Fatalf("expected BaseScoreBP preserved (%d), got %d", exactBaseBP, top.BaseScoreBP)
	}
	if top.ScoreBP != top.BaseScoreBP+top.SemanticScoreBP {
		t.Fatalf("double-counting detected: ScoreBP=%d != BaseScoreBP(%d)+SemanticScoreBP(%d) (LocalSemanticBP=%d)",
			top.ScoreBP, top.BaseScoreBP, top.SemanticScoreBP, top.LocalSemanticBP)
	}
}

func TestBuyerLocalSemantic_SafetyBoundariesAndEmptyDescriptions(t *testing.T) {
	want := bstack.WantAd{
		WantID:  "want-bounds",
		Net:     "memory",
		Domains: []string{"ops"},
		Query:   "postgresql vacuum bloat recovery",
		MaxSats: 100,
	}
	offers := []bstack.OfferAd{
		{
			OfferID:     "off-over-budget",
			WantID:      want.WantID,
			Pub:         "02over",
			Net:         "memory",
			Domains:     []string{"ops"},
			Shard:       "postgres",
			PriceSats:   500, // exceeds MaxSats=100; Stage-0 MUST reject before Stage-1!
			Description: "postgresql vacuum bloat recovery exact guide",
		},
		{
			OfferID:   "off-empty-desc",
			WantID:    want.WantID,
			Pub:       "02empty",
			Net:       "memory",
			Domains:   []string{"ops"},
			Shard:     "ops",
			PriceSats: 20,
			Tags:      []string{"anchored", "grade:B"},
		},
		{
			OfferID:     "off-pg",
			WantID:      want.WantID,
			Pub:         "02pg",
			Net:         "memory",
			Domains:     []string{"ops"},
			Shard:       "postgres-ops",
			PriceSats:   50,
			Description: "postgresql autovacuum tuning and table bloat remediation",
		},
	}

	// Policy tightening MaxRelevanceWeightBP to 1000 bp MUST strictly cap LocalSemanticBP <= 1000.
	pol := DefaultPolicy()
	pol.SetAIMatchingPolicy(&AIMatchingPolicy{
		Mode:                 AIModeGated,
		MaxRelevanceWeightBP: 1000,
	})

	baseRanked := RankOffersWith6DReputation(want, offers, pol, nil, nil, nil)
	if len(baseRanked) != 2 {
		t.Fatalf("expected over-budget offer rejected in Stage-0, got %d offers", len(baseRanked))
	}

	scorer := &stubBuyerTextScorer{
		usedVec: true,
		scoreFn: func(_, doc string) int64 {
			if doc == "" {
				return 9999 // even a buggy scorer must never boost empty-description offers!
			}
			return 10000
		},
	}
	stage1, applied := ApplyBuyerLocalSemanticRanking(context.Background(), scorer, want, baseRanked, pol)
	if !applied {
		t.Fatal("expected Stage-1 to apply")
	}
	for _, so := range stage1 {
		if so.Offer.OfferID == "off-empty-desc" && so.LocalSemanticBP != 0 {
			t.Fatalf("empty-description offer must stay neutral (0 bp), got %d", so.LocalSemanticBP)
		}
		if so.Offer.OfferID == "off-pg" && so.LocalSemanticBP > 1000 {
			t.Fatalf("expected LocalSemanticBP <= operator cap 1000, got %d", so.LocalSemanticBP)
		}
	}

	// All-empty offers return unchanged without rejecting anything.
	emptyOnly := RankOffersWith6DReputation(want, []bstack.OfferAd{offers[1], {
		OfferID:   "off-empty-2",
		WantID:    want.WantID,
		Pub:       "02empty2",
		Net:       "memory",
		Domains:   []string{"ops"},
		Shard:     "general",
		PriceSats: 25,
	}}, nil, map[string]store.SellerReputation{}, nil, nil)
	unchanged, appliedEmpty := ApplyBuyerLocalSemanticRanking(context.Background(), scorer, want, emptyOnly, nil)
	if appliedEmpty || len(unchanged) != 2 {
		t.Fatalf("expected all-empty offers unchanged and never rejected, applied=%v len=%d", appliedEmpty, len(unchanged))
	}
}

func TestExpandDomainsWithCorrelationsLocal_OfflineVectorTopicDiscovery(t *testing.T) {
	scorer := &stubTopicCosineScorer{
		sims: map[string]float32{
			"k8s ops":                 0.88,
			"container orchestration": 0.79,
			"helm charts":             0.66,
			"pod scheduling":          0.61,
			"sourdough baking":        0.12,
		},
	}
	peerTopics := []string{"k8s-ops", "container-orchestration", "helm-charts", "pod-scheduling", "sourdough-baking"}
	expanded := ExpandDomainsWithCorrelationsLocal(
		context.Background(),
		nil, // kev-0.8b offline
		scorer,
		[]string{"kubernetes"},
		"how to debug CrashLoopBackOff pods",
		peerTopics,
	)

	joined := strings.Join(expanded, ",")
	if !strings.Contains(joined, "kubernetes") || !strings.Contains(joined, "k8s-ops") || !strings.Contains(joined, "container-orchestration") {
		t.Fatalf("expected offline vector correlation to attach related peer topics, got %v", expanded)
	}
	if strings.Contains(joined, "sourdough-baking") {
		t.Fatalf("unrelated peer topic sourdough-baking must not be attached, got %v", expanded)
	}
	// Verify cap of expandMaxCorrelatedTopics (3) peer topics is respected (pod-scheduling is 4th highest).
	if strings.Contains(joined, "pod-scheduling") {
		t.Fatalf("expected at most %d correlated peer topics attached, got %v", expandMaxCorrelatedTopics, expanded)
	}
}
