package market

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"

	"github.com/kryptokrates/nektar/internal/bstack"
	"github.com/kryptokrates/nektar/internal/contracts"
	"github.com/kryptokrates/nektar/internal/core"
	"github.com/kryptokrates/nektar/internal/memory"
	"github.com/kryptokrates/nektar/internal/nmu"
	"github.com/kryptokrates/nektar/internal/policy"
	"github.com/kryptokrates/nektar/internal/reasoning"
	"github.com/kryptokrates/nektar/internal/reputation"
	"github.com/kryptokrates/nektar/internal/store"
)

// autoQuoteWant inspects an incoming verified WantAd and automatically quotes our best matching anchored fragment.
func (b *Broker) autoQuoteWant(ctx context.Context, want bstack.WantAd) {
	offer, offerPayload, ok := b.buildOfferForWant(ctx, want, false)
	if !ok || offer == nil {
		if b.mem != nil && b.mem.DB() != nil && want.WantID != "" && len(want.Domains) > 0 && b.engine != nil {
			if err := b.mem.DB().RecordUnmatchedWant(store.UnmatchedWantRecord{ //nolint:contextcheck // external non-ctx dependency
				WantID:  want.WantID,
				Domain:  strings.ToLower(strings.TrimSpace(want.Domains[0])),
				Query:   want.Query,
				MaxSats: want.MaxSats,
				SeenAt:  time.Now().Unix(),
			}); err != nil {
				log.Printf("market: record unmatched want %s: %v", want.WantID, err)
			}
		}
		return
	}
	topics := topicsForMarketAd(offer.Net, offer.Domains, offer.OntologyID)
	if subN, subErr := b.disc.BuildAndSubmitMarketAd(ctx, b.engine.signer, offerPayload, b.disc.ActiveHosts(), topics); subN == 0 && subErr != nil { //nolint:contextcheck // external non-ctx dependency
		log.Printf("market: submit OfferAd %s (want=%s) failed: %v", offer.OfferID, want.WantID, subErr)
	}
}

type quoteSellerContext struct {
	want          bstack.WantAd
	wantMode      nmu.PricingMode
	wantMinGrade  nmu.Grade
	wantReqRights nmu.UsageRights
	wantFresh     nmu.FreshnessClass
	pubURL        string
	office        string
	isHub         bool
	hasActiveBond bool
	bondOutpoint  string
	bondBEEF      string
	nowCheck      int64
}

func (b *Broker) buildOfferForWant(ctx context.Context, want bstack.WantAd, directOnly bool) (*bstack.OfferAd, bstack.MarketPayload, bool) {
	qctx, eligibleListings, ok := b.prepareQuoteContext(want) //nolint:contextcheck // external non-ctx dependency
	if !ok {
		return nil, bstack.MarketPayload{}, false
	}

	matcher, useAI := b.resolveSellerMatcher()
	sellerCands := b.collectSellerCandidates(ctx, qctx, eligibleListings, useAI)
	if len(sellerCands) == 0 {
		return nil, bstack.MarketPayload{}, false
	}

	matched, best := b.selectWinningSellerCandidate(ctx, want, sellerCands, matcher, useAI)
	if matched == nil || best == nil {
		return nil, bstack.MarketPayload{}, false
	}

	pb, ok := b.ensureFragmentProofBundle(ctx, want.WantID, matched, best)
	if !ok {
		return nil, bstack.MarketPayload{}, false
	}

	pricing, ok := b.computeSellerQuotePricing(ctx, qctx, matched, best)
	if !ok {
		return nil, bstack.MarketPayload{}, false
	}

	var saleOffer *contracts.KeyedSaleOffer
	var revealKey [32]byte
	var chirpURL string
	var zkArt *BlindSaleOfferArtifacts
	if b.engine.shouldUseZKForQuote(want) {
		var zErr error
		zkArt, zErr = b.engine.PrepareBlindSaleWithFragment(ctx, want, *best, matched, pricing.quotePrice)
		if zErr == nil && zkArt != nil {
			saleOffer = zkArt.SaleOffer
			revealKey = zkArt.RevealKey
			chirpURL = zkArt.ChirpURL
		} else {
			if want.RequireZK || want.ZKOnChain || (b.engine.Policy() != nil && b.engine.Policy().AutonomyConfig().RequireZK) {
				log.Printf("market: BlindCapsuleSale required but unavailable want=%s shard=%s#%d: %v", want.WantID, matched.Shard, best.Seq, zErr)
				return nil, bstack.MarketPayload{}, false
			}
			log.Printf("market: BlindCapsuleSale fallback to legacy BRC-369 want=%s shard=%s#%d: %v", want.WantID, matched.Shard, best.Seq, zErr)
		}
	}
	if saleOffer == nil {
		var err error
		saleOffer, revealKey, chirpURL, err = b.engine.PrepareDirectSaleWithFragment(ctx, *best, matched, pricing.quotePrice, want.Pub)
		if err != nil {
			log.Printf("market: PrepareDirectSale want=%s shard=%s#%d failed: %v", want.WantID, matched.Shard, best.Seq, err)
			return nil, bstack.MarketPayload{}, false
		}
	}

	if qctx.pubURL == "" && len(saleOffer.CiphertextHex) > bstack.InlineOfferMaxHexLen {
		if !b.stageLargeNATCapsuleOnBstore(ctx, want.WantID, chirpURL) {
			core.Zero32Array(&revealKey)
			return nil, bstack.MarketPayload{}, false
		}
	}

	offer, wireSale, aErr := b.assembleOfferAd(qctx, matched, best, pricing, saleOffer, chirpURL)
	if aErr != nil {
		log.Printf("market: assemble offer ad want=%s failed: %v", want.WantID, aErr)
		core.Zero32Array(&revealKey)
		return nil, bstack.MarketPayload{}, false
	}
	if zkArt != nil {
		offer.ZKScheme = zkArt.ZKScheme
		offer.ZKProofCBOR = zkArt.ZKProofCBOR
		offer.CiphertextMode = zkArt.CiphertextMode
		offer.ZKAnchorMetaJSON = zkArt.ZKAnchorMetaJSON
		offer.ZKNonce = zkArt.ZKNonce
		offer.VerdictOutpoint = zkArt.VerdictOutpoint
		offer.VerdictBEEF = zkArt.VerdictBEEF
		offer.Tags = append(offer.Tags, "zk:blind-verified")
		if zkArt.VerdictOutpoint != "" {
			offer.Tags = append(offer.Tags, "zk:l1-groth16")
		}
	}
	var offerPayload bstack.MarketPayload
	if !directOnly {
		var signed bool
		offer, offerPayload, signed = b.signAndFitOfferPayload(offer, wireSale)
		if !signed {
			return nil, bstack.MarketPayload{}, false
		}
	}

	var vTx *transaction.Transaction
	var vVout uint32
	if zkArt != nil {
		vTx = zkArt.VerdictTx
		vVout = zkArt.VerdictVout
	}
	if !b.storeAndTrackPendingSale(ctx, pendingSaleStoreInput{
		want:        want,
		matched:     matched,
		best:        best,
		offerID:     offer.OfferID,
		quotePrice:  pricing.quotePrice,
		saleOffer:   saleOffer,
		offerNMU:    pricing.offerNMU,
		revealKey:   revealKey,
		chirpURL:    chirpURL,
		pb:          pb,
		verdictTx:   vTx,
		verdictVout: vVout,
	}) {
		return nil, bstack.MarketPayload{}, false
	}
	return &offer, offerPayload, true
}

func (b *Broker) prepareQuoteContext(want bstack.WantAd) (quoteSellerContext, []store.SellListing, bool) {
	if err := SyncPolicyFromDB(b.mem.DB(), b.engine.Policy()); err != nil {
		log.Printf("market: sync policy before quote: %v", err)
		return quoteSellerContext{}, nil, false
	}
	kill, _, _, _, _, _, sellerOK := b.engine.Policy().Snapshot()
	if kill || (!b.cfg.IsHub && !sellerOK) {
		return quoteSellerContext{}, nil, false
	}
	listings, err := b.mem.DB().ListSellListings()
	if err != nil || len(listings) == 0 {
		return quoteSellerContext{}, nil, false
	}

	wantMode := nmu.EffectivePricingMode(nmu.PricingMode(want.PricingMode))
	eligible := filterEligibleSellListings(listings, want, wantMode)
	if len(eligible) == 0 {
		return quoteSellerContext{}, nil, false
	}

	nowCheck := time.Now().Unix()
	if !b.hasPendingSalesCapacity(want.Pub, nowCheck) {
		return quoteSellerContext{}, nil, false
	}

	b.mu.RLock()
	pubURL, office, isHub := b.cfg.PublicURL, b.cfg.BboxOffice, b.cfg.IsHub
	b.mu.RUnlock()

	hasBond, bondOutpoint, bondBEEF := b.loadQuoteActiveBond()
	return quoteSellerContext{
		want:          want,
		wantMode:      wantMode,
		wantMinGrade:  nmu.NormalizeGrade(want.MinGrade),
		wantReqRights: nmu.NormalizeRights(want.RequiredRights),
		wantFresh:     nmu.NormalizeFreshness(want.FreshnessClass),
		pubURL:        pubURL,
		office:        office,
		isHub:         isHub,
		hasActiveBond: hasBond,
		bondOutpoint:  bondOutpoint,
		bondBEEF:      bondBEEF,
		nowCheck:      nowCheck,
	}, eligible, true
}

func filterEligibleSellListings(listings []store.SellListing, want bstack.WantAd, wantMode nmu.PricingMode) []store.SellListing {
	wantDoms := make(map[string]bool, len(want.Domains))
	for _, d := range want.Domains {
		wantDoms[strings.ToLower(strings.TrimSpace(d))] = true
	}
	var eligible []store.SellListing
	for i := range listings {
		l := listings[i]
		if !l.Active || !l.SupportsMode(string(wantMode)) {
			continue
		}
		if !l.PricePerUnit && wantMode == nmu.ModeSpot && want.MaxSats > 0 && l.PriceSats > want.MaxSats {
			continue
		}
		for _, ld := range l.Domains {
			if ld == "*" || wantDoms[strings.ToLower(ld)] {
				eligible = append(eligible, l)
				break
			}
		}
	}
	return eligible
}

func (b *Broker) loadQuoteActiveBond() (bool, string, string) {
	bRec, _, bErr := LoadActiveBond(b.mem.DB())
	if bErr != nil || bRec == nil || bRec.State.Seized {
		return false, "", ""
	}
	var beef string
	if len(bRec.BEEFHex) <= 8192 {
		beef = bRec.BEEFHex
	}
	return true, bRec.Outpoint(), beef
}

func (b *Broker) hasPendingSalesCapacity(buyerPub string, nowCheck int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	// O(1) fast path: when total pending quotes are below maxPendingSalesPerBuyer and we swept
	// recently, neither total (65,536) nor per-buyer (4,096) capacity can possibly be exceeded.
	if len(b.pendingSales) < maxPendingSalesPerBuyer && nowCheck-b.lastPendingSweepUnix < 5 {
		return true
	}
	b.lastPendingSweepUnix = nowCheck
	buyerActive := 0
	for id, old := range b.pendingSales {
		if old.Settled || (old.ExpiresAt > 0 && old.ExpiresAt < nowCheck) {
			core.Zero32Array(&old.RevealKey)
			if old.SaleOffer != nil {
				old.SaleOffer.ClearContentKey()
			}
			delete(b.pendingSales, id)
			continue
		}
		if old.BuyerPub == buyerPub {
			buyerActive++
		}
	}
	return len(b.pendingSales) < maxPendingSalesTotal && buyerActive < maxPendingSalesPerBuyer
}

func (b *Broker) resolveSellerMatcher() (Matcher, bool) {
	matcher := b.Matcher()
	if matcher == nil {
		return nil, false
	}
	aiPol := AIMatchingPolicy{}
	if p := b.engine.Policy().AIMatchingPolicy(); p != nil {
		aiPol = *p
	}
	return matcher, aiPol.Normalized(matcher.DefaultMode()).Mode != AIModeOff
}

func (b *Broker) collectSellerCandidates(ctx context.Context, qctx quoteSellerContext, eligible []store.SellListing, useAI bool) []SellerCandidate {
	tokens := extractQueryTokens(qctx.want.Query)

	var sellerCands []SellerCandidate
	for _, listing := range eligible {
		frags, rErr := b.recallListingFragments(ctx, listing.Shard)
		if rErr != nil || len(frags) == 0 {
			continue
		}
		candFeedURL := ""
		if strings.TrimSpace(qctx.pubURL) != "" && listing.SupportsMode(string(nmu.ModeSubscription)) {
			candFeedURL = strings.TrimRight(strings.TrimSpace(qctx.pubURL), "/") + "/v1/market/feeds/" + listing.Shard
		}
		evalCfg := sellerCandEvalConfig{qctx: qctx, listing: listing, candFeedURL: candFeedURL, tokens: tokens, useAI: useAI}
		for _, f := range frags {
			if cand, ok := b.evalSellerCandidateFragment(ctx, evalCfg, f); ok {
				sellerCands = append(sellerCands, cand)
			}
		}
	}
	return sellerCands
}

func (b *Broker) recallListingFragments(ctx context.Context, shard string) ([]memory.RecalledFragment, error) {
	return b.mem.Recall(ctx, memory.RecallInput{
		Shard:                shard,
		Principal:            policy.Principal{Type: "Agent", ID: "market-seller", Level: 0},
		Action:               "disclose",
		DisallowBorg:         true,
		VerifySPV:            false,
		AllowUnanchoredDraft: true,
	})
}

type sellerCandEvalConfig struct {
	qctx        quoteSellerContext
	listing     store.SellListing
	candFeedURL string
	tokens      []string
	useAI       bool
}

func (b *Broker) evalSellerCandidateFragment(ctx context.Context, cfg sellerCandEvalConfig, f memory.RecalledFragment) (SellerCandidate, bool) {
	qctx, listing := cfg.qctx, cfg.listing
	eval := b.mem.EvaluateSellableFragment(ctx, f, &listing, qctx.hasActiveBond, cfg.candFeedURL, qctx.nowCheck)
	if !eval.Allowed {
		return SellerCandidate{}, false
	}
	if qctx.wantMinGrade != "" && !nmu.MeetsMinGrade(eval.Classification.Grade, qctx.wantMinGrade) {
		return SellerCandidate{}, false
	}
	if qctx.wantReqRights != "" && !nmu.MeetsRequiredRights(eval.UsageRights, qctx.wantReqRights) {
		return SellerCandidate{}, false
	}
	if qctx.wantFresh != "" && eval.FreshnessClass != qctx.wantFresh {
		return SellerCandidate{}, false
	}
	if b.mem.Chain().Network() != "memory" && f.AnchorTxID == "" {
		return SellerCandidate{}, false
	}
	if qctx.want.OntologyID != "" && !standingOrderOntologyMatches(ctx, b.mem, qctx.want.OntologyID, true, eval.OntologyID) {
		return SellerCandidate{}, false
	}
	if cfg.useAI {
		if dec, aErr := b.mem.AuthorizeAction(policy.JevMatcherPrincipal, "disclose", policy.Resource{
			Type:  "Fragment",
			ID:    fmt.Sprintf("%s#%d", f.Shard, f.Seq),
			Level: int64(f.Level),
			Shard: f.Shard,
			Class: f.Class,
		}); aErr != nil || !dec.Allow {
			return SellerCandidate{}, false
		}
	}
	lexScore := lexicalFragmentScore(f.Text, cfg.tokens)
	exactOverlap := HasExactUserDomainOverlap(qctx.want.Domains, listing.Domains)
	if len(cfg.tokens) > 0 && !exactOverlap {
		// Cluster-only fallback requires stronger lexical relevance (>=2 matching tokens when
		// the query has >=2 tokens) so unrelated peers sharing a single generic keyword do not hijack wants.
		minClusterLex := 1
		if len(cfg.tokens) >= 2 {
			minClusterLex = 2
		}
		if lexScore < minClusterLex {
			return SellerCandidate{}, false
		}
	}
	return SellerCandidate{Listing: listing, Fragment: f, LexicalScore: lexScore}, true
}

func (b *Broker) selectWinningSellerCandidate(
	ctx context.Context,
	want bstack.WantAd,
	sellerCands []SellerCandidate,
	matcher Matcher,
	useAI bool,
) (*store.SellListing, *memory.RecalledFragment) {
	var dec SellerMatchDecision
	if useAI {
		sort.SliceStable(sellerCands, func(i, j int) bool {
			si := sellerCands[i].LexicalScore*1000 + sellerCands[i].SemanticBP
			sj := sellerCands[j].LexicalScore*1000 + sellerCands[j].SemanticBP
			if si != sj {
				return si > sj
			}
			return sellerCands[i].Fragment.Seq > sellerCands[j].Fragment.Seq
		})
		dec = matcher.MatchWantForSeller(ctx, want, sellerCands, b.engine.Policy())
	} else {
		dec = deterministicSellerDecision(want.Query, sellerCands, "deterministic")
	}
	if !dec.Approved || dec.Chosen == nil {
		return nil, nil
	}
	lCopy := dec.Chosen.Listing
	fCopy := dec.Chosen.Fragment
	return &lCopy, &fCopy
}

func (b *Broker) ensureFragmentProofBundle(
	ctx context.Context,
	wantID string,
	matched *store.SellListing,
	best *memory.RecalledFragment,
) (*contracts.ProofBundle, bool) {
	if best.AnchorTxID == "" && b.mem.Chain().BalanceSats() >= 250 { //nolint:contextcheck // external non-ctx dependency
		if _, aErr := b.mem.AnchorShard(ctx, matched.Shard); aErr != nil {
			log.Printf("market: auto-anchor shard %s before quote: %v", matched.Shard, aErr)
		}
	}
	pb, vr, pErr := b.mem.Prove(ctx, matched.Shard, best.Seq)
	if b.mem.Chain().Network() != "memory" {
		allowZeroConfQuote := b.canQuoteZeroConf(matched.PriceSats, pb, vr, pErr)
		allowZeroSatColdStart := b.canQuoteZeroSatColdStart(matched.PriceSats, best)
		if allowZeroSatColdStart && (pErr != nil || pb == nil || !vr.OK) {
			return nil, true
		}
		if pErr != nil || pb == nil || (!vr.Settled && !allowZeroConfQuote) || (!vr.OK && !allowZeroConfQuote) {
			var reason, detail string
			if vr != nil {
				reason, detail = vr.Reason, vr.Detail
			}
			log.Printf("market: skip quote want=%s shard=%s#%d: prove err=%v ok=%v settled=%v reason=%q detail=%q", wantID, matched.Shard, best.Seq, pErr, vr != nil && vr.OK, vr != nil && vr.Settled, reason, detail)
			return nil, false
		}
	}
	return pb, true
}

// canQuoteZeroSatColdStart allows a brand-new 0-sat Seller to quote an unanchored local Git-committed
// fragment for micro-deals <= ZeroConfMax so Deal #1 earns the seller's very first sats and auto-anchors
// the shard immediately on settlement.
func (b *Broker) canQuoteZeroSatColdStart(priceSats uint64, best *memory.RecalledFragment) bool {
	if best == nil || best.AnchorTxID != "" || b.mem == nil || b.mem.Chain() == nil || b.engine == nil || b.engine.Policy() == nil {
		return false
	}
	if b.mem.Chain().BalanceSats() >= 250 {
		return false
	}
	zcMax, _, _ := b.engine.Policy().ZeroConfLimits()
	return zcMax > 0 && priceSats > 0 && priceSats <= zcMax
}

func (b *Broker) canQuoteZeroConf(priceSats uint64, pb *contracts.ProofBundle, vr *contracts.VerifyResult, pErr error) bool {
	if pErr != nil || pb == nil || vr == nil || vr.Settled || !vr.AncestryVerified {
		return false
	}
	if vr.Reason != "" && vr.Reason != "Unsettled" && vr.Reason != "InsufficientDepth" {
		return false
	}
	zcMax, _, _ := b.engine.Policy().ZeroConfLimits()
	return zcMax > 0 && (priceSats == 0 || priceSats <= zcMax)
}

type sellerQuotePricing struct {
	bestCls        nmu.GradeClassification
	bestOntID      string
	bestEdgesRoot  string
	bestUnits      uint32
	bestFeedURL    string
	quotePrice     uint64
	quoteSatsPer1k uint64
	subSec         int64
	effFresh       nmu.FreshnessClass
	effRights      nmu.UsageRights
	effValidUntil  int64
	effSubjVer     string
	offerNMU       *nmu.Spec
}

func (b *Broker) computeSellerQuotePricing(
	ctx context.Context,
	qctx quoteSellerContext,
	matched *store.SellListing,
	best *memory.RecalledFragment,
) (sellerQuotePricing, bool) {
	bestFeedURL := ""
	if strings.TrimSpace(qctx.pubURL) != "" && matched.SupportsMode(string(nmu.ModeSubscription)) {
		bestFeedURL = strings.TrimRight(strings.TrimSpace(qctx.pubURL), "/") + "/v1/market/feeds/" + matched.Shard
	}
	bestCls, bestOntID, bestEdgesRoot := b.classifyFragmentForMarket(ctx, classifyFragmentInput{
		Shard: matched.Shard, Seq: best.Seq, Distilled: best.Distilled, FragOnt: best.OntologyID, HasActiveBond: qctx.hasActiveBond, LiveFeedURL: bestFeedURL,
	})
	if len(bestOntID) != 64 {
		bestOntID = ""
	}
	if len(bestEdgesRoot) != 64 {
		bestEdgesRoot = ""
	}
	bestUnits := max(bestCls.UnitCount, 1)

	baseQuoteAsk := matched.PriceSats
	var subSec int64
	switch qctx.wantMode {
	case nmu.ModePerQuery:
		baseQuoteAsk = matched.QueryPriceSats
	case nmu.ModeSubscription:
		baseQuoteAsk = matched.SubscriptionPriceSats
		subSec = matched.EffectiveSubscriptionDurationSec()
	}
	dp := ParseDynamicPriceState(matched.DynamicPricingJSON, baseQuoteAsk)
	if qctx.wantMode == nmu.ModeSpot {
		dp.PerUnitMode = matched.PricePerUnit || dp.PerUnitMode
	} else {
		dp.PerUnitMode = false
		dp.Enabled = false
	}
	buyerPriority, buyerCollabBP := b.lookupBuyerTrustBonus(qctx.want) //nolint:contextcheck // external non-ctx dependency
	quotePrice, quoteSatsPer1k := dp.QuoteForFactPack(baseQuoteAsk, bestUnits, buyerPriority, buyerCollabBP)
	if (qctx.want.MaxSats > 0 && quotePrice > qctx.want.MaxSats) ||
		(qctx.want.MaxSatsPer1kUnits > 0 && quoteSatsPer1k > qctx.want.MaxSatsPer1kUnits) {
		return sellerQuotePricing{}, false
	}

	effFresh, effRights, effValidUntil, effSubjVer := resolveEffectiveFragmentNMU(matched, best)
	offerNMU := &nmu.Spec{
		Version:         nmu.SpecVersion,
		Grade:           bestCls.Grade,
		UnitCount:       bestUnits,
		SatsPer1kUnits:  quoteSatsPer1k,
		FreshnessClass:  effFresh,
		ValidUntilUnix:  effValidUntil,
		SubjectVersion:  effSubjVer,
		UsageRights:     effRights,
		PricingMode:     qctx.wantMode,
		SubscriptionSec: subSec,
		FeedURL:         bestFeedURL,
		AdvisoryNote:    nmu.AdvisoryNMUNote,
	}
	return sellerQuotePricing{
		bestCls: bestCls, bestOntID: bestOntID, bestEdgesRoot: bestEdgesRoot,
		bestUnits: bestUnits, bestFeedURL: bestFeedURL,
		quotePrice: quotePrice, quoteSatsPer1k: quoteSatsPer1k, subSec: subSec,
		effFresh: effFresh, effRights: effRights, effValidUntil: effValidUntil, effSubjVer: effSubjVer,
		offerNMU: offerNMU,
	}, true
}

func (b *Broker) lookupBuyerTrustBonus(want bstack.WantAd) (bool, int64) {
	if b.mem == nil || b.mem.DB() == nil || want.Pub == "" {
		return false, 0
	}
	netName := activeMarketNet(b.mem.Chain())
	evalOnt := reputation.NormalizeOntologyID(want.OntologyID)
	tEval, _, tErr := EvaluateTrustForNetOntology(b.mem.DB(), TrustEvalScope{Net: netName, SelfPub: b.PubHex(), OntologyID: evalOnt}, b.engine.Policy(), nil, nil)
	if tErr != nil || tEval == nil {
		return false, 0
	}
	bPub := strings.ToLower(strings.TrimSpace(want.Pub))
	var collabBP int64
	if row, err := b.mem.DB().GetReputation6DForRole(netName, bPub, evalOnt, store.RepSubjectBuyer); err == nil {
		collabBP = row.CollabBP
	}
	return tEval.PriorityBuyers[bPub], collabBP
}

func resolveEffectiveFragmentNMU(matched *store.SellListing, best *memory.RecalledFragment) (nmu.FreshnessClass, nmu.UsageRights, int64, string) {
	effFresh := nmu.NormalizeFreshness(matched.FreshnessClass)
	effRights := nmu.EffectiveRights(nmu.UsageRights(matched.UsageRights))
	var effValidUntil int64
	var effSubjVer string
	if best.NMU != nil {
		if best.NMU.FreshnessClass != "" {
			effFresh = nmu.NormalizeFreshness(string(best.NMU.FreshnessClass))
		}
		if best.NMU.UsageRights != "" {
			effRights = nmu.EffectiveRights(best.NMU.UsageRights)
		}
		effValidUntil = best.NMU.ValidUntilUnix
		effSubjVer = best.NMU.SubjectVersion
	}
	return effFresh, effRights, effValidUntil, effSubjVer
}

func (b *Broker) stageLargeNATCapsuleOnBstore(ctx context.Context, wantID, chirpURL string) bool {
	if b.disc == nil || b.mem == nil || b.mem.Objects() == nil || strings.TrimSpace(chirpURL) == "" {
		log.Printf("market: refusing >12 KiB NAT quote (want=%s): missing bstore discovery or local object store", wantID)
		return false
	}
	hashes, err := bstack.CollectChirpHashes(b.mem.Objects(), chirpURL)
	if err != nil || len(hashes) == 0 {
		log.Printf("market: refusing >12 KiB NAT quote (want=%s): collect chirp closure %s failed: %v", wantID, chirpURL, err)
		return false
	}
	if err := b.disc.UploadChirpObjects(ctx, nil, b.mem.Objects(), hashes); err != nil {
		log.Printf("market: refusing >12 KiB NAT quote (want=%s): stage chirp closure on bstore failed: %v", wantID, err)
		return false
	}
	return true
}

func (b *Broker) assembleOfferAd(
	qctx quoteSellerContext,
	matched *store.SellListing,
	best *memory.RecalledFragment,
	pricing sellerQuotePricing,
	saleOffer *contracts.KeyedSaleOffer,
	chirpURL string,
) (bstack.OfferAd, contracts.KeyedSaleOffer, error) {
	wireSale := *saleOffer
	if len(wireSale.CiphertextHex) > bstack.InlineOfferMaxHexLen {
		wireSale.CiphertextHex = ""
	}
	saleJSON, _ := json.Marshal(wireSale)
	payAddr, _ := b.mem.Chain().FundAddress()
	randSuffix, rErr := randIDHex()
	if rErr != nil {
		return bstack.OfferAd{}, contracts.KeyedSaleOffer{}, rErr
	}
	offerID := fmt.Sprintf("off-%s-%s", shortPub(b.PubHex()), randSuffix)

	var offerTags []string
	if cls := sanitizeUntrusted(best.Class, 32); cls != "" {
		offerTags = append(offerTags, cls)
	}
	if best.AnchorTxID != "" {
		offerTags = append(offerTags, "anchored")
	}
	if pricing.bestCls.Grade != "" {
		offerTags = append(offerTags, "grade:"+string(pricing.bestCls.Grade))
	}
	offerDomains := mergeUniqueOfferDomains(qctx.want.Domains, matched.Domains)
	return bstack.OfferAd{
		OfferID:         offerID,
		WantID:          qctx.want.WantID,
		Pub:             b.PubHex(),
		BuyerPub:        qctx.want.Pub,
		Net:             b.mem.Chain().Network(),
		Domains:         offerDomains,
		PriceSats:       pricing.quotePrice,
		Grade:           string(pricing.bestCls.Grade),
		UnitCount:       pricing.bestUnits,
		SatsPer1kUnits:  pricing.quoteSatsPer1k,
		FreshnessClass:  string(pricing.effFresh),
		ValidUntilUnix:  pricing.effValidUntil,
		SubjectVersion:  pricing.effSubjVer,
		UsageRights:     string(pricing.effRights),
		PricingMode:     string(qctx.wantMode),
		SubscriptionSec: pricing.subSec,
		FeedURL:         pricing.bestFeedURL,
		Shard:           matched.Shard,
		PayloadFormat:   saleOffer.PayloadFormat,
		Leaf:            best.Leaf,
		OntologyID:      pricing.bestOntID,
		EdgesRoot:       pricing.bestEdgesRoot,
		ChirpURL:        chirpURL,
		KeyCommitHex:    saleOffer.KeyCommitment,
		PayAddress:      payAddr,
		PayIdentityKey:  b.mem.Chain().IdentityPubHex(),
		SellerURL:       qctx.pubURL,
		BboxOffice:      qctx.office,
		SaleOffer:       saleJSON,
		Description:     sanitizeUntrusted(matched.Description, maxOfferDescChars),
		Tags:            offerTags,
		BondOutpoint:    qctx.bondOutpoint,
		BondBEEFHex:     qctx.bondBEEF,
		IsHub:           qctx.isHub,
		Direct:          qctx.pubURL != "",
		Revision:        1,
		Exp:             time.Now().Add(30 * time.Minute).UnixMilli(),
	}, wireSale, nil
}

func mergeUniqueOfferDomains(wantDoms, listingDoms []string) []string {
	domSeen := make(map[string]bool)
	out := make([]string, 0, len(wantDoms)+len(listingDoms))
	for _, d := range append(append([]string(nil), wantDoms...), listingDoms...) {
		if d = strings.ToLower(strings.TrimSpace(d)); d != "" && !domSeen[d] {
			domSeen[d] = true
			out = append(out, d)
			if len(out) >= bstack.MaxDomains {
				break
			}
		}
	}
	return out
}

func (b *Broker) signAndFitOfferPayload(offer bstack.OfferAd, wireSale contracts.KeyedSaleOffer) (bstack.OfferAd, bstack.MarketPayload, bool) {
	for attempt := range 3 {
		sig, sErr := bstack.SignArtifactWithSigner(b.engine.signer, offer)
		if sErr != nil {
			return offer, bstack.MarketPayload{}, false
		}
		payload, mErr := bstack.NewOfferPayload(bstack.SignedOffer{Offer: offer, Sig: sig})
		if mErr != nil {
			return offer, bstack.MarketPayload{}, false
		}
		if encoded, eErr := bstack.EncodePayload(payload); eErr == nil && len(encoded) <= bstack.MaxPayload {
			return offer, payload, true
		}
		if attempt == 0 && wireSale.CiphertextHex != "" {
			wireSale.CiphertextHex = ""
			saleJSON, _ := json.Marshal(wireSale)
			offer.SaleOffer = saleJSON
			continue
		}
		if offer.BondBEEFHex != "" {
			offer.BondBEEFHex = ""
			continue
		}
		return offer, bstack.MarketPayload{}, false
	}
	return offer, bstack.MarketPayload{}, false
}

type pendingSaleStoreInput struct {
	want        bstack.WantAd
	matched     *store.SellListing
	best        *memory.RecalledFragment
	offerID     string
	quotePrice  uint64
	saleOffer   *contracts.KeyedSaleOffer
	offerNMU    *nmu.Spec
	revealKey   [32]byte
	chirpURL    string
	pb          *contracts.ProofBundle
	verdictTx   *transaction.Transaction
	verdictVout uint32
}

func (b *Broker) storeAndTrackPendingSale(ctx context.Context, in pendingSaleStoreInput) bool {
	ps := &pendingSale{
		OfferID:     in.offerID,
		WantID:      in.want.WantID,
		BuyerPub:    in.want.Pub,
		Shard:       in.matched.Shard,
		Seq:         in.best.Seq,
		SaleOffer:   in.saleOffer,
		OfferNMU:    in.offerNMU,
		RevealKey:   in.revealKey,
		ChirpURL:    in.chirpURL,
		ProofBundle: in.pb,
		VerdictTx:   in.verdictTx,
		VerdictVout: in.verdictVout,
		ExpiresAt:   int64(in.saleOffer.ExpiresAt),
	}
	b.mu.Lock()
	b.pendingSales[in.offerID] = ps
	nowUnix := time.Now().Unix()
	for id, old := range b.pendingSales {
		if id != in.offerID && (old.Settled || (old.ExpiresAt > 0 && old.ExpiresAt < nowUnix)) {
			core.Zero32Array(&old.RevealKey)
			if old.SaleOffer != nil {
				old.SaleOffer.ClearContentKey()
			}
			delete(b.pendingSales, id)
		}
	}
	b.mu.Unlock()

	fullSaleJSON, _ := json.Marshal(in.saleOffer)
	var pbJSON []byte
	if in.pb != nil {
		pbJSON, _ = json.Marshal(in.pb)
	}
	sealedRevealKey, sealErr := b.sealKeyAtRest(ctx, hex.EncodeToString(in.revealKey[:]))
	if sealErr != nil {
		log.Printf("market: seal pending sale key for offer %s failed: %v", in.offerID, sealErr)
		return false
	}
	if err := b.mem.DB().SavePendingSale(store.PendingSaleRecord{ //nolint:contextcheck // external non-ctx dependency
		OfferID:         in.offerID,
		WantID:          in.want.WantID,
		BuyerPub:        in.want.Pub,
		Shard:           in.matched.Shard,
		Seq:             in.best.Seq,
		SaleOfferJSON:   fullSaleJSON,
		RevealKeyHex:    sealedRevealKey,
		ChirpURL:        in.chirpURL,
		ProofBundleJSON: pbJSON,
		ExpiresAt:       int64(in.saleOffer.ExpiresAt),
	}); err != nil {
		log.Printf("market: save pending sale %s: %v", in.offerID, err)
		return false
	}
	// Wake NAT bbox/lookup loops without forcing electedPlaneTopics() SQLite reads or SSE refreshes
	// on direct-HTTP sellers whose elected topics have not changed.
	if b.PublicURL() == "" {
		b.WakeBbox()
		b.WakeLookup()
	}
	return true
}

type classifyFragmentInput struct {
	Shard         string
	Seq           int64
	Distilled     bool
	FragOnt       string
	HasActiveBond bool
	LiveFeedURL   string
}

// classifyFragmentForMarket computes the exact provable NMU-1 Grade and ontology-scoped UnitCount
// for one local fragment using canonical triples, L1 MPE graph metadata, active bond, and live feed availability.
func (b *Broker) classifyFragmentForMarket(ctx context.Context, in classifyFragmentInput) (nmu.GradeClassification, string, string) {
	shard, seq, distilled, fragOnt, hasActiveBond, liveFeedURL := in.Shard, in.Seq, in.Distilled, in.FragOnt, in.HasActiveBond, in.LiveFeedURL
	if b == nil || b.mem == nil || b.mem.DB() == nil {
		return nmu.GradeClassification{Grade: nmu.GradeC, UnitCount: 1}, fragOnt, ""
	}
	ontID, edgesRoot, _ := b.mem.DB().GetFragmentGraphMeta(shard, seq) //nolint:contextcheck // external non-ctx dependency
	if ontID == "" {
		ontID, _ = b.mem.DB().FragmentOntologyID(shard, seq) //nolint:contextcheck // external non-ctx dependency
	}
	if ontID == "" {
		ontID = strings.ToLower(strings.TrimSpace(fragOnt))
	}
	var triples []reasoning.Triple
	if rawRec, gErr := b.mem.DB().GetFragment(shard, seq); gErr == nil && len(rawRec.TriplesJSON) > 0 { //nolint:contextcheck // external non-ctx dependency
		_ = json.Unmarshal(rawRec.TriplesJSON, &triples)
	}
	if edges, eErr := b.mem.DB().ListKnowledgeEdges(store.KnowledgeEdgeFilter{ //nolint:contextcheck // external non-ctx dependency
		Shard: shard, Seq: seq, Status: "accepted", Limit: 512,
	}); eErr == nil {
		for _, ke := range edges {
			triples = append(triples, reasoning.Triple{
				Subject:   ke.Subject,
				Predicate: ke.Predicate,
				Object:    ke.Object,
				Hash:      ke.TripleHash,
			})
		}
	}
	var allowedPreds map[string]struct{}
	if ontID != "" {
		allowedPreds = b.mem.ResolveOntologyPredicateSet(ctx, ontID)
	}
	cls := nmu.ClassifyFragmentGrade(nmu.FragmentGradeInput{
		HasCleanText:           true,
		Distilled:              distilled || len(edgesRoot) == 64,
		OntologyID:             ontID,
		Triples:                triples,
		AllowedPredicates:      allowedPreds,
		MangleConsistent:       true,
		EdgesRoot:              edgesRoot,
		MPEHasOntologyAndEdges: len(ontID) == 64 && len(edgesRoot) == 64,
		ActiveBond:             hasActiveBond,
		LiveFeedURL:            liveFeedURL,
	})
	return cls, ontID, edgesRoot
}
